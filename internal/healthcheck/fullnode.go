package healthcheck

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/viper"

	"github.com/chia-network/go-chia-libs/pkg/types"
)

func (h *Healthcheck) fullNodeReceive(resp *types.WebsocketResponse) {
	var blockHeight uint32

	if resp.Command != "get_blockchain_state" {
		return
	}

	var envelope struct {
		Success         *bool           `json:"success"`
		BlockchainState json.RawMessage `json:"blockchain_state"`
	}
	err := json.Unmarshal(resp.Data, &envelope)
	if err != nil {
		log.Errorf("Error unmarshalling: %s\n", err.Error())
		return
	}
	if envelope.Success != nil && !*envelope.Success {
		return
	}
	stateData := bytes.TrimSpace(envelope.BlockchainState)
	if len(stateData) == 0 || bytes.Equal(stateData, []byte("null")) {
		return
	}

	block := &types.WebsocketBlockchainState{}
	if err := json.Unmarshal(resp.Data, block); err != nil {
		log.Errorf("Error unmarshalling: %s\n", err.Error())
		return
	}
	blockHeight = block.BlockchainState.Peak.OrEmpty().Height
	syncMode := block.BlockchainState.Sync.SyncMode
	synced := block.BlockchainState.Sync.Synced

	now := time.Now()

	h.fullNodeMu.Lock()
	h.fullNodeSyncMode = syncMode
	h.lastFullNodeSyncStateTime = now

	// Edge case, but we should be sure block height is increasing.
	// While syncing, a restored snapshot may leave us above the current peak.
	if syncMode && block.BlockchainState.Peak.IsPresent() && blockHeight < h.lastHeight {
		h.lastHeight = blockHeight
	}

	if blockHeight > h.lastHeight {
		if synced {
			h.lastSyncedTime = now
		}

		h.lastHeight = blockHeight
		h.lastHeightTime = now
	}
	h.fullNodeMu.Unlock()
}

func (h *Healthcheck) requestBlockchainState() error {
	if h.websocketDown.Load() {
		return nil
	}
	if h.requestBlockchainStateFn != nil {
		return h.requestBlockchainStateFn()
	}
	if h.client == nil {
		return nil
	}
	_, _, err := h.client.FullNodeService.GetBlockchainState()
	return err
}

// FullNodeCheckLoop runs a loop checking if full node ports are open
func (h *Healthcheck) FullNodeCheckLoop() {
	for {
		h.fullNodeCheckOnce()

		// Loop every thirty seconds, or healthcheckthreshold/2 if the threshold is less than 15seconds
		time.Sleep(min(30*time.Second, viper.GetDuration("healthcheck-threshold")/2))
	}
}

func (h *Healthcheck) fullNodeCheckOnce() {
	if err := h.requestBlockchainState(); err != nil {
		log.Errorf("Error requesting full node blockchain state: %s\n", err.Error())
	}

	if h.chiaConfig == nil {
		return
	}

	if !isPortOpen(viper.GetString("hostname"), h.chiaConfig.FullNode.Port) {
		log.Errorf("Full node port %d is not open", h.chiaConfig.FullNode.Port)
		return
	}
	if !isPortOpen(viper.GetString("hostname"), h.chiaConfig.FullNode.RPCPort) {
		log.Errorf("Full node RPC port %d is not open", h.chiaConfig.FullNode.RPCPort)
		return
	}
	h.fullNodeMu.Lock()
	h.lastFullNodeActivity = time.Now()
	h.fullNodeMu.Unlock()
}

// Healthcheck endpoint for the full node service as a whole
func (h *Healthcheck) fullNodeHealthcheck() func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		h.fullNodeMu.RLock()
		lastHeightTime := h.lastHeightTime
		h.fullNodeMu.RUnlock()
		timeMetricHealthcheckHelper(lastHeightTime, w, r)
	}
}

// Startup endpoint will be successful when the full node is running and the peak height is increasing
func (h *Healthcheck) fullNodeStartup() func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		h.fullNodeMu.RLock()
		lastHeightTime := h.lastHeightTime
		h.fullNodeMu.RUnlock()
		timeMetricHealthcheckHelper(lastHeightTime, w, r)
	}
}

// Readiness endpoint will be successful when the full node is synced
func (h *Healthcheck) fullNodeReadiness() func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		h.fullNodeMu.RLock()
		lastSyncedTime := h.lastSyncedTime
		h.fullNodeMu.RUnlock()
		timeMetricHealthcheckHelper(lastSyncedTime, w, r)
	}
}

// Liveness endpoint will be successful when the full node is running and the peak height is increasing
func (h *Healthcheck) fullNodeLiveness() func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		h.fullNodeMu.RLock()
		lastHeightTime := h.lastHeightTime
		h.fullNodeMu.RUnlock()
		timeMetricHealthcheckHelper(lastHeightTime, w, r)
	}
}

// Ports endpoint will be successful when the full node peer and RPC ports are listening on the host
func (h *Healthcheck) fullNodePorts() func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		h.fullNodeMu.RLock()
		lastFullNodeActivity := h.lastFullNodeActivity
		h.fullNodeMu.RUnlock()
		timeMetricHealthcheckHelper(lastFullNodeActivity, w, r)
	}
}

// Syncing endpoint will be successful when the full node is actively syncing
func (h *Healthcheck) fullNodeSyncing() func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		h.fullNodeMu.RLock()
		syncMode := h.fullNodeSyncMode
		lastSyncStateTime := h.lastFullNodeSyncStateTime
		h.fullNodeMu.RUnlock()

		if syncMode {
			timeMetricHealthcheckHelper(lastSyncStateTime, w, r)
			return
		}

		w.WriteHeader(http.StatusInternalServerError)
		_, err := fmt.Fprintf(w, "Not OK")
		if err != nil {
			log.Errorf("Error writing healthcheck response %s\n", err.Error())
		}
	}
}
