package healthcheck

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/spf13/viper"

	"github.com/chia-network/go-chia-libs/pkg/config"
	"github.com/chia-network/go-chia-libs/pkg/rpc"
	"github.com/chia-network/go-chia-libs/pkg/types"
)

type testDaemonRequest struct {
	Command     string          `json:"command"`
	Origin      string          `json:"origin"`
	Destination string          `json:"destination"`
	RequestID   string          `json:"request_id"`
	Data        json.RawMessage `json:"data"`
}

type testDaemonConn struct {
	conn     *websocket.Conn
	writeMu  sync.Mutex
	services map[string]bool
}

func (c *testDaemonConn) writeJSON(v interface{}) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.conn.WriteJSON(v)
}

type testDaemonServer struct {
	mu    sync.Mutex
	conns map[*testDaemonConn]bool
}

func newTestDaemonServer() *testDaemonServer {
	return &testDaemonServer{conns: map[*testDaemonConn]bool{}}
}

func (s *testDaemonServer) addConn(c *testDaemonConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conns[c] = true
}

func (s *testDaemonServer) removeConn(c *testDaemonConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, c)
}

func (s *testDaemonServer) addService(c *testDaemonConn, service string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.services[service] = true
}

func (s *testDaemonServer) connectionsFor(service string) []*testDaemonConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []*testDaemonConn
	for c := range s.conns {
		if c.services[service] {
			result = append(result, c)
		}
	}
	return result
}

func (s *testDaemonServer) serveWS(w http.ResponseWriter, r *http.Request) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(_ *http.Request) bool { return true },
	}
	wsConn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &testDaemonConn{conn: wsConn, services: map[string]bool{}}
	s.addConn(c)
	defer func() {
		s.removeConn(c)
		_ = wsConn.Close()
	}()

	for {
		_, msg, err := wsConn.ReadMessage()
		if err != nil {
			return
		}
		var req testDaemonRequest
		if err := json.Unmarshal(msg, &req); err != nil {
			continue
		}

		switch {
		case req.Command == "register_service":
			var sub types.WebsocketSubscription
			if err := json.Unmarshal(req.Data, &sub); err != nil {
				continue
			}
			s.addService(c, sub.Service)
			resp := map[string]interface{}{
				"command":     "register_service",
				"ack":         true,
				"origin":      "daemon",
				"destination": req.Origin,
				"request_id":  req.RequestID,
				"data":        map[string]interface{}{"success": true},
			}
			if err := c.writeJSON(resp); err != nil {
				return
			}
		case req.Destination == "chia_full_node":
			resp := map[string]interface{}{
				"command":     "get_blockchain_state",
				"ack":         true,
				"origin":      "chia_full_node",
				"destination": req.Origin,
				"request_id":  req.RequestID,
				"data": map[string]interface{}{
					"success": true,
					"blockchain_state": map[string]interface{}{
						"peak": map[string]interface{}{"height": 1000},
						"sync": map[string]interface{}{"sync_mode": true, "synced": false},
					},
				},
			}
			for _, target := range s.connectionsFor(req.Origin) {
				if err := target.writeJSON(resp); err != nil {
					continue
				}
			}
		}
	}
}

func generateTestCert(t *testing.T, dir string) (tls.Certificate, string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("failed to create certificate: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("failed to marshal key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	certPath := filepath.Join(dir, "daemon.crt")
	keyPath := filepath.Join(dir, "daemon.key")
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatalf("failed to write certificate: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatalf("failed to write key: %v", err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("failed to load key pair: %v", err)
	}
	return cert, certPath, keyPath
}

func goroutineDump() string {
	size := 1 << 20
	for {
		buf := make([]byte, size)
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return string(buf[:n])
		}
		size *= 2
	}
}

func countListenerGoroutines() int {
	return strings.Count(goroutineDump(), "websocketclient.(*WebsocketClient).listen(")
}

func TestWebsocketReceiveClosesFirstMessage(t *testing.T) {
	h := &Healthcheck{firstMessage: make(chan struct{})}

	h.websocketReceive(nil, errors.New("simulated delivery error"))

	select {
	case <-h.firstMessage:
	case <-time.After(time.Second):
		t.Fatalf("firstMessage was not closed on error delivery")
	}

	h.websocketReceive(&types.WebsocketResponse{}, nil)
}

func TestOpenWebsocketStartup(t *testing.T) {
	viper.Reset()
	viper.Set("healthcheck-threshold", 5*time.Minute)
	viper.Set("hostname", "127.0.0.1")
	t.Cleanup(viper.Reset)

	tempDir := t.TempDir()
	serverCert, certPath, keyPath := generateTestCert(t, tempDir)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to pick free port: %v", err)
	}
	daemonPort := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("failed to release port: %v", err)
	}

	daemon := newTestDaemonServer()
	mux := http.NewServeMux()
	mux.HandleFunc("/", daemon.serveWS)
	httpServer := &http.Server{Handler: mux}
	tlsListener, err := tls.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", daemonPort), &tls.Config{
		Certificates: []tls.Certificate{serverCert},
	})
	if err != nil {
		t.Fatalf("failed to start TLS listener: %v", err)
	}
	go func() {
		_ = httpServer.Serve(tlsListener)
	}()
	t.Cleanup(func() {
		_ = httpServer.Close()
		_ = tlsListener.Close()
	})

	cfg := config.ChiaConfig{
		ChiaRoot:   tempDir,
		DaemonPort: uint16(daemonPort),
		DaemonSSL: config.SSLConfig{
			PrivateCRT: filepath.Base(certPath),
			PrivateKey: filepath.Base(keyPath),
		},
	}

	const iterations = 30
	for i := 0; i < iterations; i++ {
		// Compare against a baseline because the library's listener goroutine does
		// not exit when the client is closed.
		baseListeners := countListenerGoroutines()

		client, err := rpc.NewClient(
			rpc.ConnectionModeWebsocket,
			rpc.WithManualConfig(cfg),
			rpc.WithBaseURL(&url.URL{Scheme: "wss", Host: "127.0.0.1"}),
		)
		if err != nil {
			t.Fatalf("iteration %d: failed to create client: %v", i, err)
		}

		h := &Healthcheck{
			chiaConfig:   &cfg,
			client:       client,
			firstMessage: make(chan struct{}),
		}
		t.Cleanup(func() {
			_ = h.client.Close()
		})

		if err := h.OpenWebsocket(); err != nil {
			t.Fatalf("iteration %d: OpenWebsocket failed: %v", i, err)
		}
		if err := h.requestBlockchainState(); err != nil {
			t.Fatalf("iteration %d: requestBlockchainState failed: %v", i, err)
		}

		deadline := time.Now().Add(5 * time.Second)
		for {
			rr := callSyncingEndpoint(h)
			if rr.Code == http.StatusOK {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("iteration %d: syncing endpoint did not return 200, last code %d", i, rr.Code)
			}
			time.Sleep(5 * time.Millisecond)
		}

		listeners := countListenerGoroutines() - baseListeners
		if listeners != 1 {
			t.Fatalf("iteration %d: expected 1 listener goroutine for client, found %d", i, listeners)
		}

		if err := h.client.Close(); err != nil {
			t.Fatalf("iteration %d: failed to close client: %v", i, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
