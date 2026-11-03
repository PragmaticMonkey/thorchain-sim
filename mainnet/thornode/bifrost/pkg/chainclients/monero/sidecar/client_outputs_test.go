package sidecar

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"gitlab.com/thorchain/thornode/v3/config"
)

func TestClientOutputs(t *testing.T) {
	t.Parallel()

	expectedPath := "/v1/monero/outputs/thorpub1vault%2Fwith%3Fchars"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != expectedPath {
			http.Error(w, "unexpected path: "+r.URL.EscapedPath(), http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(Outputs{
			Outputs: []Output{
				{
					TxHash:          "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					OutputIndex:     3,
					Amount:          12345,
					Height:          77,
					KeyImage:        "bbbb",
					Spent:           false,
					SubaddressMajor: 2,
					SubaddressMinor: 0,
				},
			},
		})
	}))
	defer server.Close()

	signer, err := NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	if err != nil {
		t.Fatalf("new frost signer: %v", err)
	}

	outputs, err := signer.Outputs("thorpub1vault/with?chars")
	if err != nil {
		t.Fatalf("GetOutputs failed: %v", err)
	}
	if len(outputs) != 1 {
		t.Fatalf("expected one output, got %d", len(outputs))
	}
	if outputs[0].OutputIndex != 3 || outputs[0].Amount != 12345 || outputs[0].Height != 77 {
		t.Fatalf("unexpected output payload: %+v", outputs[0])
	}
}

func TestClientOutputsHTTPError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer server.Close()

	signer, err := NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	if err != nil {
		t.Fatalf("new frost signer: %v", err)
	}

	_, err = signer.Outputs("thorpub1vault")
	if err == nil {
		t.Fatal("expected GetOutputs error")
	}
	if !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestClientMarkObservedUsesCanonicalRequestAndReturnsProof(t *testing.T) {
	t.Parallel()

	txHash := strings.Repeat("a", 64)
	blockHash := strings.Repeat("b", 64)
	txKey := strings.Repeat("c", 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/monero/outputs/mark-observed" {
			http.NotFound(w, r)
			return
		}
		var req MarkObservedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.VaultPubKey != "thorpub1vault" || req.TxHash != txHash || req.Height != 77 || req.BlockHash != blockHash {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(Transfer{
			TxID:        txHash,
			TxKey:       txKey,
			Address:     "destination",
			FromAddress: "source",
			VaultPubKey: "thorpub1vault",
			Amount:      123,
			Fee:         45,
			Height:      77,
			Origin:      OutgoingOriginChainCommitted,
			SpentOutputRefs: []SpentRef{{
				TxHash:      strings.Repeat("d", 64),
				OutputIndex: 2,
				KeyImage:    strings.Repeat("e", 64),
			}},
		})
	}))
	defer server.Close()

	signer, err := NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	if err != nil {
		t.Fatalf("new frost signer: %v", err)
	}
	proof, err := signer.MarkObserved("thorpub1vault", strings.ToUpper(txHash), 77, strings.ToUpper(blockHash))
	if err != nil {
		t.Fatalf("mark observed: %v", err)
	}
	if proof.TxID != txHash || proof.TxKey != txKey || proof.Fee != 45 || len(proof.SpentOutputRefs) != 1 {
		t.Fatalf("unexpected proof: %+v", proof)
	}
}

// A source-vault member binds peer-reported spent refs to every tracked output,
// spent ones included, through the adapter.
func TestFrostAdapterVaultOutputsIncludesSpent(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/v1/monero/outputs/thorpub1vault" || r.URL.Query().Get("view") != "all" {
			http.Error(w, "unexpected request: "+r.URL.String(), http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(Outputs{
			Outputs: []Output{
				{TxHash: "aa", OutputIndex: 1, Amount: 7, KeyImage: "kk", Spent: true, State: "spent"},
				{TxHash: "bb", OutputIndex: 2, Amount: 9, State: "reserved"},
				{TxHash: "cc", OutputIndex: 3, Amount: 11, Spent: true},
				{TxHash: "dd", OutputIndex: 4, Amount: 13},
			},
		})
	}))
	defer server.Close()

	signer, err := NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	if err != nil {
		t.Fatalf("new frost signer: %v", err)
	}
	outputs, err := NewFrostAdapter(signer).FrostVaultOutputs(context.Background(), "thorpub1vault")
	if err != nil {
		t.Fatalf("FrostVaultOutputs failed: %v", err)
	}
	want := []string{"aa:1:7:kk:spent", "bb:2:9::reserved", "cc:3:11::spent", "dd:4:13::unspent"}
	if len(outputs) != len(want) {
		t.Fatalf("got %d outputs, want %d", len(outputs), len(want))
	}
	for i, o := range outputs {
		got := strings.Join([]string{o.TxHash, strconv.FormatUint(uint64(o.OutputIndex), 10), strconv.FormatUint(o.Amount, 10), o.KeyImage, o.State}, ":")
		if got != want[i] {
			t.Fatalf("output %d = %s, want %s", i, got, want[i])
		}
	}
}

// A node adopts a result below threshold+1 only once its daemon holds the
// transaction; the adapter asks the sidecar's tx-exists endpoint.
func TestFrostAdapterTxExists(t *testing.T) {
	t.Parallel()

	const known = "796951f78acfdef8a5bb14b93955adb144e24aaac23c95d4581edecf138147f8"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/exists") {
			http.Error(w, "unexpected request: "+r.URL.String(), http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(TxExistsResp{Exists: strings.Contains(r.URL.Path, "/"+known+"/")})
	}))
	defer server.Close()

	signer, err := NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	if err != nil {
		t.Fatalf("new frost signer: %v", err)
	}
	adapter := NewFrostAdapter(signer)
	for hash, want := range map[string]bool{known: true, strings.Repeat("ab", 32): false} {
		got, err := adapter.FrostTxExists(context.Background(), hash)
		if err != nil {
			t.Fatalf("FrostTxExists(%s): %v", hash, err)
		}
		if got != want {
			t.Fatalf("FrostTxExists(%s) = %v, want %v", hash, got, want)
		}
	}
}

// The FROST coordinator bounds each sidecar call by the time left to wait for a
// result; the adapter must honour that deadline, and its own lifecycle stop,
// instead of the HTTP client's much longer timeout.
func TestFrostAdapterCallsEndWithTheirContext(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)

	signer, err := NewClientWithEndpoint(config.BifrostChainConfiguration{}, server.URL)
	if err != nil {
		t.Fatalf("new frost signer: %v", err)
	}
	stop := make(chan struct{})
	adapters := map[string]struct {
		adapter *FrostAdapter
		ctx     func() (context.Context, context.CancelFunc)
	}{
		"call deadline": {
			adapter: NewFrostAdapter(signer),
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 50*time.Millisecond)
			},
		},
		"lifecycle stop": {
			adapter: NewFrostAdapterWithStop(signer, stop),
			ctx: func() (context.Context, context.CancelFunc) {
				time.AfterFunc(50*time.Millisecond, func() { close(stop) })
				return context.WithCancel(context.Background())
			},
		},
	}
	for name, tc := range adapters {
		ctx, cancel := tc.ctx()
		start := time.Now()
		_, existsErr := tc.adapter.FrostTxExists(ctx, strings.Repeat("ab", 32))
		_, outputsErr := tc.adapter.FrostVaultOutputs(ctx, "thorpub1vault")
		cancel()
		if existsErr == nil || outputsErr == nil {
			t.Fatalf("%s: hung sidecar calls returned without error: %v, %v", name, existsErr, outputsErr)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("%s: hung sidecar calls took %s", name, elapsed)
		}
	}
}
