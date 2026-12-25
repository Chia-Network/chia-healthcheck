package healthcheck

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chia-network/go-chia-libs/pkg/config"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/viper"

	"github.com/chia-network/go-chia-libs/pkg/rpc"
	"github.com/chia-network/go-chia-libs/pkg/types"
)

// Healthcheck is the main container for the app
type Healthcheck struct {
	healthcheckPort uint16
	client          *rpc.Client
	chiaConfig      *config.ChiaConfig

	// Optional override used by tests to simulate requesting blockchain state
	requestBlockchainStateFn func() error

	// Last time the full node was synced
	lastSyncedTime time.Time

	// Last block height we received
	lastHeight uint32

	// Time we received the last block height
	lastHeightTime time.Time

	// Latest observed full node sync mode
	fullNodeSyncMode bool

	// Last time we received a get_blockchain_state message
	lastFullNodeSyncStateTime time.Time

	// Protects all full-node height, sync state, and activity state
	fullNodeMu sync.RWMutex

	// Last full node activity
	lastFullNodeActivity time.Time

	// True while the websocket is disconnected and attempting to reconnect
	websocketDown atomic.Bool

	// Closed when the first websocket message arrives
	firstMessage     chan struct{}
	firstMessageOnce sync.Once

	// Last time we got a successful DNS response
	lastDNSTime time.Time
	// Last time we got a successful DNS response with at least one peer
	lastDNSTimeGT1 time.Time

	// Time we got a good response from the timelord
	lastTimelordTime time.Time

	// Last time the farmer received new SP info from the full node
	lastFarmerTime time.Time

	// Last time harvester looked for plots eligible to farm
	lastHarvesterTime time.Time

	// Last time harvester looked for plots eligible to farm AND had > 0 plots
	lastHarvesterTimeWithPlots time.Time
}

// NewHealthcheck returns a new instance of healthcheck
func NewHealthcheck(port uint16, logLevel log.Level) (*Healthcheck, error) {
	var err error

	healthcheck := &Healthcheck{
		healthcheckPort: port,
		firstMessage:    make(chan struct{}),
	}

	log.SetLevel(logLevel)

	chiaConfig, err := config.GetChiaConfig()
	if err != nil {
		return nil, err
	}
	healthcheck.chiaConfig = chiaConfig
	healthcheck.client, err = rpc.NewClient(rpc.ConnectionModeWebsocket, rpc.WithManualConfig(*chiaConfig), rpc.WithBaseURL(&url.URL{
		Scheme: "wss",
		Host:   viper.GetString("hostname"),
	}))
	if err != nil {
		return nil, err
	}

	return healthcheck, nil
}

// OpenWebsocket sets up the RPC client and subscribes to relevant topics
func (h *Healthcheck) OpenWebsocket() error {
	_, err := h.client.AddHandler(h.websocketReceive)
	if err != nil {
		return err
	}

	h.client.AddDisconnectHandler(h.disconnectHandler)
	h.client.AddReconnectHandler(h.reconnectHandler)

	err = h.client.Subscribe("metrics")
	if err != nil {
		return err
	}

	// Each request starts a listener without a lock in go-chia-libs. Wait for the
	// first reply so one listener is running before the next request.
	if h.firstMessage != nil {
		select {
		case <-h.firstMessage:
		case <-time.After(10 * time.Second):
			if h.client != nil {
				_ = h.client.Close()
			}
			return fmt.Errorf("timed out waiting for the daemon to acknowledge the subscription")
		}
	}

	if err := h.client.SubscribeSelf(); err != nil {
		return err
	}

	return nil
}

// StartServer starts the metrics server
func (h *Healthcheck) StartServer() error {
	log.Printf("Starting healthcheck server on port %d", h.healthcheckPort)

	http.HandleFunc("/healthz", returnOk)
	http.HandleFunc("/full_node", h.fullNodeHealthcheck())
	http.HandleFunc("/full_node/startup", h.fullNodeStartup())
	http.HandleFunc("/full_node/readiness", h.fullNodeReadiness())
	http.HandleFunc("/full_node/liveness", h.fullNodeLiveness())
	http.HandleFunc("/full_node/ports", h.fullNodePorts())
	http.HandleFunc("/full_node/syncing", h.fullNodeSyncing())
	http.HandleFunc("/seeder", h.seederHealthcheck())
	http.HandleFunc("/seeder/readiness", h.seederReadiness())
	http.HandleFunc("/timelord", h.timelordHealthcheck())
	http.HandleFunc("/timelord/readiness", h.timelordHealthcheck())
	http.HandleFunc("/farmer", h.farmerHealthcheck())
	http.HandleFunc("/harvester", h.harvesterHealthcheck())
	http.HandleFunc("/harvester/with-plots", h.harvesterHealthcheckWithPlots())
	return http.ListenAndServe(fmt.Sprintf(":%d", h.healthcheckPort), nil)
}

func (h *Healthcheck) websocketReceive(resp *types.WebsocketResponse, err error) {
	if h.firstMessage != nil {
		h.firstMessageOnce.Do(func() { close(h.firstMessage) })
	}

	if err != nil {
		log.Errorf("Websocket received err: %s\n", err.Error())
		return
	}

	log.Printf("recv: %s %s\n", resp.Origin, resp.Command)
	log.Debugf("origin: %s command: %s destination: %s data: %s\n", resp.Origin, resp.Command, resp.Destination, string(resp.Data))

	switch resp.Origin {
	case "chia_full_node":
		h.fullNodeReceive(resp)
	case "chia_wallet":
		h.walletReceive(resp)
	case "chia_crawler":
		h.crawlerReceive(resp)
	case "chia_timelord":
		h.timelordReceive(resp)
	case "chia_harvester":
		h.harvesterReceive(resp)
	case "chia_farmer":
		h.farmerReceive(resp)
	}
}

func (h *Healthcheck) walletReceive(resp *types.WebsocketResponse) {}

func (h *Healthcheck) crawlerReceive(resp *types.WebsocketResponse) {}

func (h *Healthcheck) disconnectHandler() {
	log.Debug("Calling disconnect handlers")

	h.websocketDown.Store(true)

	h.fullNodeMu.Lock()
	h.fullNodeSyncMode = false
	h.lastFullNodeSyncStateTime = time.Time{}
	h.fullNodeMu.Unlock()

	// @TODO should we mark unhealthy immediately?
}

func (h *Healthcheck) reconnectHandler() {
	log.Debug("Calling reconnect handlers")
	if h.client != nil {
		err := h.client.Subscribe("metrics")
		if err != nil {
			log.Errorf("Error subscribing to metrics events: %s\n", err.Error())
		}
	}
	h.websocketDown.Store(false)
}

func returnOk(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, err := fmt.Fprintf(w, "Ok")
	if err != nil {
		log.Errorf("Error writing healthcheck response %s\n", err.Error())
	}
}

func timeMetricHealthcheckHelper(lastTime time.Time, w http.ResponseWriter, r *http.Request) {
	if time.Since(lastTime) < viper.GetDuration("healthcheck-threshold") {
		w.WriteHeader(http.StatusOK)
		_, err := fmt.Fprintf(w, "Ok")
		if err != nil {
			log.Errorf("Error writing healthcheck response %s\n", err.Error())
		}
	} else {
		w.WriteHeader(http.StatusInternalServerError)
		_, err := fmt.Fprintf(w, "Not OK")
		if err != nil {
			log.Errorf("Error writing healthcheck response %s\n", err.Error())
		}
	}
}

func isPortOpen(host string, port uint16) bool {
	address := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	conn, err := net.DialTimeout("tcp", address, 5*time.Second)
	if err != nil {
		// Port is not open or the host is unreachable
		return false
	}
	_ = conn.Close()
	return true
}
