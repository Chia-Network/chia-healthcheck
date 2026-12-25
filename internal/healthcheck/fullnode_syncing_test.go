package healthcheck

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/spf13/viper"

	"github.com/chia-network/go-chia-libs/pkg/config"
	"github.com/chia-network/go-chia-libs/pkg/types"
)

func setupSyncingTest(t *testing.T) *Healthcheck {
	t.Helper()
	viper.Reset()
	viper.Set("healthcheck-threshold", 5*time.Minute)
	t.Cleanup(viper.Reset)
	return &Healthcheck{}
}

func makeBlockchainStateResponse(t *testing.T, command string, height uint32, syncMode bool, synced bool) *types.WebsocketResponse {
	t.Helper()
	payload := map[string]interface{}{
		"blockchain_state": map[string]interface{}{
			"peak": map[string]interface{}{
				"height": height,
			},
			"sync": map[string]interface{}{
				"sync_mode": syncMode,
				"synced":    synced,
			},
		},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("failed to marshal payload: %v", err)
	}
	return &types.WebsocketResponse{
		Command: command,
		Origin:  "chia_full_node",
		Data:    data,
	}
}

func callSyncingEndpoint(h *Healthcheck) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/full_node/syncing", nil)
	rr := httptest.NewRecorder()
	h.fullNodeSyncing()(rr, req)
	return rr
}

func TestFullNodeSyncingInitialState(t *testing.T) {
	h := setupSyncingTest(t)

	rr := callSyncingEndpoint(h)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rr.Code)
	}
	if rr.Body.String() != "Not OK" {
		t.Fatalf("expected Not OK, got %q", rr.Body.String())
	}
}

func TestFullNodeSyncingActive(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false))

	rr := callSyncingEndpoint(h)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	if rr.Body.String() != "Ok" {
		t.Fatalf("expected Ok, got %q", rr.Body.String())
	}
}

func TestFullNodeSyncingActiveWithoutHeightIncrease(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, false, true))

	rr := callSyncingEndpoint(h)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 before sync, got %d", rr.Code)
	}

	// Same height, now syncing
	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false))

	rr = callSyncingEndpoint(h)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}

	// Lower height (e.g. weight proof sync or snapshot), still syncing
	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 500, true, false))

	rr = callSyncingEndpoint(h)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	if rr.Body.String() != "Ok" {
		t.Fatalf("expected Ok, got %q", rr.Body.String())
	}
}

func TestFullNodeSyncingNotSyncing(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, false, true))

	rr := callSyncingEndpoint(h)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rr.Code)
	}
	if rr.Body.String() != "Not OK" {
		t.Fatalf("expected Not OK, got %q", rr.Body.String())
	}
}

func TestFullNodeSyncingStale(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false))

	h.fullNodeMu.Lock()
	h.lastFullNodeSyncStateTime = time.Now().Add(-10 * time.Minute)
	h.fullNodeMu.Unlock()

	rr := callSyncingEndpoint(h)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rr.Code)
	}
	if rr.Body.String() != "Not OK" {
		t.Fatalf("expected Not OK, got %q", rr.Body.String())
	}
}

func TestFullNodeSyncingTransitionToSynced(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false))
	if rr := callSyncingEndpoint(h); rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, false, true))
	if rr := callSyncingEndpoint(h); rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 after sync completed, got %d", rr.Code)
	}
}

func TestFullNodeSyncingIgnoresOtherCommands(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false))

	// Different command with sync_mode false should not change recorded state
	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_connections", 1000, false, true))

	rr := callSyncingEndpoint(h)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
}

func TestFullNodeSyncingIgnoresInvalidJSON(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false))

	h.fullNodeReceive(&types.WebsocketResponse{
		Command: "get_blockchain_state",
		Origin:  "chia_full_node",
		Data:    json.RawMessage(`{"blockchain_state":`),
	})

	rr := callSyncingEndpoint(h)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
}

func TestFullNodeHealthcheckUnchanged(t *testing.T) {
	h := setupSyncingTest(t)

	// Fresh sync state must not make /full_node healthy
	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false))
	h.fullNodeMu.Lock()
	h.lastHeightTime = time.Now().Add(-10 * time.Minute)
	h.fullNodeMu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/full_node", nil)
	rr := httptest.NewRecorder()
	h.fullNodeHealthcheck()(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rr.Code)
	}

	// /full_node only depends on lastHeightTime
	h.fullNodeMu.Lock()
	h.lastHeightTime = time.Now()
	h.fullNodeMu.Unlock()
	req = httptest.NewRequest(http.MethodGet, "/full_node", nil)
	rr = httptest.NewRecorder()
	h.fullNodeHealthcheck()(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
}

func TestFullNodeSyncingConcurrency(t *testing.T) {
	h := setupSyncingTest(t)

	handlers := []func(http.ResponseWriter, *http.Request){
		h.fullNodeHealthcheck(),
		h.fullNodeStartup(),
		h.fullNodeReadiness(),
		h.fullNodeLiveness(),
		h.fullNodeSyncing(),
	}

	var wg sync.WaitGroup
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func(offset uint32) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				syncMode := j%2 == 0
				h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", uint32(j)+offset, syncMode, !syncMode))
			}
		}(uint32(r * 7))
	}

	for _, handler := range handlers {
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(handler func(http.ResponseWriter, *http.Request)) {
				defer wg.Done()
				for j := 0; j < 100; j++ {
					req := httptest.NewRequest(http.MethodGet, "/full_node", nil)
					rr := httptest.NewRecorder()
					handler(rr, req)
					if rr.Code != http.StatusOK && rr.Code != http.StatusInternalServerError {
						t.Errorf("unexpected status code: %d", rr.Code)
					}
				}
			}(handler)
		}
	}
	wg.Wait()
}

func TestFullNodeDisconnectClearsSyncState(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false))
	if rr := callSyncingEndpoint(h); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 before disconnect, got %d", rr.Code)
	}

	h.disconnectHandler()

	if rr := callSyncingEndpoint(h); rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 after disconnect, got %d", rr.Code)
	}

	h.fullNodeMu.RLock()
	syncMode := h.fullNodeSyncMode
	lastSyncStateTime := h.lastFullNodeSyncStateTime
	h.fullNodeMu.RUnlock()
	if syncMode {
		t.Fatalf("expected sync mode to be cleared on disconnect")
	}
	if !lastSyncStateTime.IsZero() {
		t.Fatalf("expected sync state time to be zero on disconnect, got %v", lastSyncStateTime)
	}
}

func TestFullNodeSnapshotLowerHeightWhileSyncing(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, false, true))

	// A lower peak observed while syncing resets the tracked height.
	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 500, true, false))

	h.fullNodeMu.Lock()
	lastHeight := h.lastHeight
	if lastHeight != 500 {
		h.fullNodeMu.Unlock()
		t.Fatalf("expected lastHeight to reset to 500, got %d", lastHeight)
	}
	h.lastHeightTime = time.Now().Add(-10 * time.Minute)
	h.fullNodeMu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/full_node", nil)
	rr := httptest.NewRecorder()
	h.fullNodeHealthcheck()(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 before catch-up progress, got %d", rr.Code)
	}

	// Increasing heights after the reset count as progress again.
	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 510, true, false))

	h.fullNodeMu.RLock()
	lastHeight = h.lastHeight
	lastHeightTime := h.lastHeightTime
	h.fullNodeMu.RUnlock()
	if lastHeight != 510 {
		t.Fatalf("expected lastHeight 510, got %d", lastHeight)
	}
	if time.Since(lastHeightTime) >= time.Minute {
		t.Fatalf("expected recent lastHeightTime, got %v", lastHeightTime)
	}

	req = httptest.NewRequest(http.MethodGet, "/full_node", nil)
	rr = httptest.NewRecorder()
	h.fullNodeHealthcheck()(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 after catch-up progress, got %d", rr.Code)
	}
	if rr := callSyncingEndpoint(h); rr.Code != http.StatusOK {
		t.Fatalf("expected syncing endpoint 200, got %d", rr.Code)
	}
}

func TestFullNodeLowerHeightNotSyncingDoesNotReset(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, false, true))
	past := time.Now().Add(-10 * time.Minute)
	h.fullNodeMu.Lock()
	h.lastHeightTime = past
	h.fullNodeMu.Unlock()

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 900, false, true))
	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 950, false, true))

	h.fullNodeMu.RLock()
	lastHeight := h.lastHeight
	lastHeightTime := h.lastHeightTime
	h.fullNodeMu.RUnlock()
	if lastHeight != 1000 {
		t.Fatalf("expected lastHeight to remain 1000, got %d", lastHeight)
	}
	if !lastHeightTime.Equal(past) {
		t.Fatalf("expected lastHeightTime to remain %v, got %v", past, lastHeightTime)
	}

	req := httptest.NewRequest(http.MethodGet, "/full_node", nil)
	rr := httptest.NewRecorder()
	h.fullNodeHealthcheck()(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when height stays below old peak, got %d", rr.Code)
	}
}

func TestFullNodePollingRequestsState(t *testing.T) {
	h := setupSyncingTest(t)
	viper.Set("hostname", "127.0.0.1")
	h.chiaConfig = &config.ChiaConfig{
		FullNode: config.FullNodeConfig{
			PortConfig: config.PortConfig{Port: 0, RPCPort: 0},
		},
	}

	calls := 0
	h.requestBlockchainStateFn = func() error {
		calls++
		return errors.New("simulated request error")
	}

	// fullNodeCheckOnce is the per-iteration body of FullNodeCheckLoop.
	h.fullNodeCheckOnce()
	h.fullNodeCheckOnce()

	if calls != 2 {
		t.Fatalf("expected 2 blockchain state requests, got %d", calls)
	}
}

func TestFullNodeNilClientDoesNotPanic(t *testing.T) {
	h := &Healthcheck{}

	if err := h.requestBlockchainState(); err != nil {
		t.Fatalf("expected nil client request to be a no-op, got %v", err)
	}
	h.fullNodeCheckOnce()
}

func TestFullNodeSyncingWebsocketResponse(t *testing.T) {
	h := setupSyncingTest(t)

	resp := makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false)
	h.websocketReceive(resp, nil)

	rr := callSyncingEndpoint(h)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
}

func TestFullNodePollingSkippedWhileWebsocketDown(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false))

	calls := 0
	h.requestBlockchainStateFn = func() error {
		calls++
		return nil
	}

	h.disconnectHandler()
	if !h.websocketDown.Load() {
		t.Fatalf("expected websocketDown to be true after disconnect")
	}

	h.fullNodeCheckOnce()
	if calls != 0 {
		t.Fatalf("expected polling to be skipped while websocket is down, got %d calls", calls)
	}
	if !h.websocketDown.Load() {
		t.Fatalf("expected websocketDown to remain true while down")
	}

	h.reconnectHandler()
	if h.websocketDown.Load() {
		t.Fatalf("expected websocketDown to be false after reconnect")
	}

	h.fullNodeCheckOnce()
	if calls != 1 {
		t.Fatalf("expected polling to resume after reconnect, got %d calls", calls)
	}
}

func TestFullNodeSyncingIgnoresFailedReply(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false))
	if rr := callSyncingEndpoint(h); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 before failed reply, got %d", rr.Code)
	}

	h.fullNodeMu.RLock()
	prevSyncTime := h.lastFullNodeSyncStateTime
	prevSyncedTime := h.lastSyncedTime
	h.fullNodeMu.RUnlock()

	h.fullNodeReceive(&types.WebsocketResponse{
		Command: "get_blockchain_state",
		Origin:  "chia_full_node",
		Data:    json.RawMessage(`{"success": false}`),
	})
	if rr := callSyncingEndpoint(h); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 after failed reply without state, got %d", rr.Code)
	}

	h.fullNodeReceive(&types.WebsocketResponse{
		Command: "get_blockchain_state",
		Origin:  "chia_full_node",
		Data:    json.RawMessage(`{"success": false, "blockchain_state": {"peak": {"height": 2000}, "sync": {"sync_mode": false, "synced": true}}}`),
	})
	if rr := callSyncingEndpoint(h); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 after failed reply with state, got %d", rr.Code)
	}

	h.fullNodeMu.RLock()
	height := h.lastHeight
	syncTime := h.lastFullNodeSyncStateTime
	syncedTime := h.lastSyncedTime
	syncMode := h.fullNodeSyncMode
	h.fullNodeMu.RUnlock()

	if !syncMode {
		t.Fatalf("expected sync mode to remain true")
	}
	if height != 1000 {
		t.Fatalf("expected height to remain 1000, got %d", height)
	}
	if !syncTime.Equal(prevSyncTime) {
		t.Fatalf("expected sync state time unchanged, got %v instead of %v", syncTime, prevSyncTime)
	}
	if !syncedTime.Equal(prevSyncedTime) {
		t.Fatalf("expected synced time unchanged, got %v instead of %v", syncedTime, prevSyncedTime)
	}
}

func TestFullNodeSyncingIgnoresMissingOrNullBlockchainState(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false))
	if rr := callSyncingEndpoint(h); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 before missing state replies, got %d", rr.Code)
	}

	replies := []string{
		`{}`,
		`{"success": true}`,
		`{"blockchain_state": null}`,
		`{"success": true, "blockchain_state": null}`,
	}

	for _, reply := range replies {
		h.fullNodeReceive(&types.WebsocketResponse{
			Command: "get_blockchain_state",
			Origin:  "chia_full_node",
			Data:    json.RawMessage(reply),
		})
		if rr := callSyncingEndpoint(h); rr.Code != http.StatusOK {
			t.Fatalf("expected 200 after reply %s, got %d", reply, rr.Code)
		}

		h.fullNodeMu.RLock()
		height := h.lastHeight
		syncMode := h.fullNodeSyncMode
		h.fullNodeMu.RUnlock()
		if !syncMode {
			t.Fatalf("expected sync mode to remain true after reply %s", reply)
		}
		if height != 1000 {
			t.Fatalf("expected height to remain 1000 after reply %s, got %d", reply, height)
		}
	}
}

func TestFullNodeSyncingMissingPeakPreservesHeight(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false))

	replies := []string{
		`{"success": true, "blockchain_state": {"peak": null, "sync": {"sync_mode": true, "synced": false}}}`,
		`{"blockchain_state": {"sync": {"sync_mode": true, "synced": false}}}`,
	}

	for _, reply := range replies {
		h.fullNodeReceive(&types.WebsocketResponse{
			Command: "get_blockchain_state",
			Origin:  "chia_full_node",
			Data:    json.RawMessage(reply),
		})
		if rr := callSyncingEndpoint(h); rr.Code != http.StatusOK {
			t.Fatalf("expected 200 after reply %s, got %d", reply, rr.Code)
		}

		h.fullNodeMu.RLock()
		height := h.lastHeight
		syncMode := h.fullNodeSyncMode
		h.fullNodeMu.RUnlock()
		if !syncMode {
			t.Fatalf("expected sync mode to remain true after reply %s", reply)
		}
		if height != 1000 {
			t.Fatalf("expected height to remain 1000 after reply %s, got %d", reply, height)
		}
	}

	// A lower present peak while syncing still resets the tracked height.
	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 500, true, false))

	h.fullNodeMu.RLock()
	height := h.lastHeight
	syncMode := h.fullNodeSyncMode
	h.fullNodeMu.RUnlock()
	if !syncMode {
		t.Fatalf("expected sync mode to remain true after lower peak")
	}
	if height != 500 {
		t.Fatalf("expected height to reset to 500, got %d", height)
	}
	if rr := callSyncingEndpoint(h); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 after lower peak, got %d", rr.Code)
	}
}

func TestFullNodeSyncingValidReplyStillClearsSyncing(t *testing.T) {
	h := setupSyncingTest(t)

	h.fullNodeReceive(makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false))
	if rr := callSyncingEndpoint(h); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 before synced reply, got %d", rr.Code)
	}

	h.fullNodeReceive(&types.WebsocketResponse{
		Command: "get_blockchain_state",
		Origin:  "chia_full_node",
		Data:    json.RawMessage(`{"success": true, "blockchain_state": {"peak": {"height": 1000}, "sync": {"sync_mode": false, "synced": true}}}`),
	})
	if rr := callSyncingEndpoint(h); rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 after valid synced reply, got %d", rr.Code)
	}
}

func TestFullNodePortsActivityConcurrency(t *testing.T) {
	h := setupSyncingTest(t)

	ln1, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer func() { _ = ln1.Close() }()
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	defer func() { _ = ln2.Close() }()

	viper.Set("hostname", "127.0.0.1")
	h.chiaConfig = &config.ChiaConfig{
		FullNode: config.FullNodeConfig{
			PortConfig: config.PortConfig{
				Port:    uint16(ln1.Addr().(*net.TCPAddr).Port),
				RPCPort: uint16(ln2.Addr().(*net.TCPAddr).Port),
			},
		},
	}
	h.requestBlockchainStateFn = func() error { return nil }

	responses := []*types.WebsocketResponse{
		makeBlockchainStateResponse(t, "get_blockchain_state", 1000, true, false),
		makeBlockchainStateResponse(t, "get_blockchain_state", 1001, false, true),
	}
	portsHandler := h.fullNodePorts()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(offset int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				h.fullNodeCheckOnce()
				h.fullNodeReceive(responses[(j+offset)%len(responses)])
			}
		}(i)
	}

	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				req := httptest.NewRequest(http.MethodGet, "/full_node/ports", nil)
				rr := httptest.NewRecorder()
				portsHandler(rr, req)
				if rr.Code != http.StatusOK && rr.Code != http.StatusInternalServerError {
					t.Errorf("unexpected status code: %d", rr.Code)
				}
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 25; j++ {
			h.disconnectHandler()
		}
	}()

	wg.Wait()
}
