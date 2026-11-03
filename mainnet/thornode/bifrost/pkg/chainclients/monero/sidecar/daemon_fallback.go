package sidecar

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// daemon RPC types — used only by the optional fallback path. They are
// intentionally kept unexported; outside callers should use Client.ChainHeight
// / Client.ChainBlock which hide the transport choice.

type daemonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type daemonRPCResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *daemonRPCError `json:"error"`
}

type daemonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *daemonRPCError) Error() string {
	if e == nil {
		return ""
	}
	message := strings.TrimSpace(e.Message)
	if message == "" {
		return fmt.Sprintf("daemon rpc error %d", e.Code)
	}
	return remoteApplicationError(fmt.Sprintf("monerod-json-rpc/%d", e.Code), message).Error()
}

type daemonGetInfoResp struct {
	Height       int64  `json:"height"`
	TopBlockHash string `json:"top_block_hash"`
}

type daemonGetBlockParams struct {
	Height int64 `json:"height"`
}

type daemonBlockHeader struct {
	Height   int64  `json:"height"`
	Reward   uint64 `json:"reward"`
	Hash     string `json:"hash"`
	PrevHash string `json:"prev_hash"`
}

type daemonGetBlockResp struct {
	BlockHeader daemonBlockHeader `json:"block_header"`
	TxHashes    []string          `json:"tx_hashes"`
	JSON        string            `json:"json"`
}

type daemonBlockJSON struct {
	TxHashes []string `json:"tx_hashes"`
}

func parseDaemonEndpointURL(endpoint string) (*url.URL, error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return nil, fmt.Errorf("monero rpc host is empty")
	}
	// Only default the scheme when there is none. Matching on a lowercase
	// "http://" prefix instead would prepend a second scheme to "HTTPS://host",
	// which parses as host "HTTPS" and slips past the allowlist below, leaving a
	// mis-cased or wrong scheme accepted as a garbage host.
	if !strings.Contains(endpoint, "://") {
		endpoint = "http://" + endpoint
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		// Do not wrap url.Error: it embeds the full input and may disclose
		// credentials an operator accidentally placed in the URL.
		return nil, errors.New("invalid monero rpc host URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("invalid monero rpc host scheme %q", parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Hostname()) == "" {
		return nil, fmt.Errorf("invalid monero rpc host")
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("monero rpc host must not contain URL credentials; use daemon username/password fields")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" || parsed.ForceQuery {
		return nil, fmt.Errorf("monero rpc host must not contain a query or fragment")
	}
	return parsed, nil
}

func normalizeDaemonEndpoint(parsed *url.URL) string {
	if parsed == nil {
		return ""
	}
	copied := *parsed
	copied.Path = strings.TrimSuffix(strings.TrimSuffix(copied.Path, "/"), "/json_rpc")
	return strings.TrimSuffix(copied.String(), "/")
}

func (c *Client) hasDaemonRPC() bool {
	return c != nil && c.daemonClient != nil && strings.TrimSpace(c.daemonEndpoint) != ""
}

func (c *Client) daemonHeightContext(ctx context.Context) (int64, error) {
	var out daemonGetInfoResp
	if err := c.daemonRPCContext(ctx, "get_info", struct{}{}, &out); err != nil {
		return 0, err
	}
	if out.Height <= 0 {
		return 0, fmt.Errorf("daemon returned invalid height %d", out.Height)
	}
	return out.Height - 1, nil
}

func (c *Client) daemonBlockContext(ctx context.Context, height int64) (ChainBlock, error) {
	tipHeight, err := c.daemonHeightContext(ctx)
	if err != nil {
		return ChainBlock{}, err
	}
	if height > tipHeight {
		return ChainBlock{}, fmt.Errorf("%w: %d", ErrUnavailableBlock, height)
	}

	var out daemonGetBlockResp
	if err := c.daemonRPCContext(ctx, "get_block", daemonGetBlockParams{Height: height}, &out); err != nil {
		return ChainBlock{}, err
	}

	txHashes := out.TxHashes
	if len(txHashes) == 0 && strings.TrimSpace(out.JSON) != "" {
		var parsed daemonBlockJSON
		if err := json.Unmarshal([]byte(out.JSON), &parsed); err == nil && len(parsed.TxHashes) > 0 {
			txHashes = parsed.TxHashes
		}
	}

	return ChainBlock{
		Height:       out.BlockHeader.Height,
		Reward:       out.BlockHeader.Reward,
		Hash:         out.BlockHeader.Hash,
		PreviousHash: out.BlockHeader.PrevHash,
		TxHashes:     txHashes,
	}, nil
}

func (c *Client) daemonRPCContext(ctx context.Context, method string, params any, out any) error {
	if !c.hasDaemonRPC() {
		return fmt.Errorf("monero daemon rpc is not configured")
	}

	body, err := json.Marshal(daemonRPCRequest{
		JSONRPC: "2.0",
		ID:      "0",
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return fmt.Errorf("fail to marshal monero daemon request payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.daemonEndpoint+"/json_rpc", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("fail to create monero daemon request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.daemonUsername != "" {
		req.SetBasicAuth(c.daemonUsername, c.daemonPassword)
	}

	resp, err := c.daemonClient.Do(req)
	if err != nil {
		return fmt.Errorf("fail to call monero daemon rpc %s: %w", method, err)
	}
	defer func() {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()

	if resp.StatusCode >= http.StatusBadRequest {
		respBody, truncated, readErr := readBoundedErrorBody(resp.Body)
		if readErr != nil {
			return fmt.Errorf("fail to read monero daemon error response: %w", readErr)
		}
		return newHTTPError("monerod-json-rpc/"+method, resp.StatusCode, respBody, truncated)
	}
	respBody, err := readBoundedResponseBody(resp.Body, maxResponseBytes)
	if err != nil {
		return fmt.Errorf("fail to read monero daemon response: %w", err)
	}
	if out == nil {
		return nil
	}
	if len(respBody) == 0 {
		return fmt.Errorf("monero daemon rpc %s returned empty response body", method)
	}

	var env daemonRPCResponse
	if err = json.Unmarshal(respBody, &env); err != nil {
		return fmt.Errorf("fail to unmarshal monero daemon rpc response: %w", err)
	}
	if env.Error != nil {
		return env.Error
	}
	if len(env.Result) == 0 {
		return fmt.Errorf("monero daemon rpc %s returned empty result", method)
	}
	if err = json.Unmarshal(env.Result, out); err != nil {
		return fmt.Errorf("fail to unmarshal monero daemon rpc result: %w", err)
	}
	return nil
}

func isUnavailableBlock(err error) bool {
	return errors.Is(err, ErrUnavailableBlock)
}

// CanonicalEvidenceReader pins the complete proof to one configured backend.
// A failed direct read never falls back independently inside canonical evidence.
type CanonicalEvidenceReader struct {
	client *Client
	direct bool
}

func (c *Client) CanonicalEvidence() *CanonicalEvidenceReader {
	return &CanonicalEvidenceReader{client: c, direct: c.hasDaemonRPC()}
}

func (r *CanonicalEvidenceReader) ID() [sha256.Size]byte {
	endpoint := "sidecar:" + r.client.endpoint
	if r.direct {
		endpoint = "daemon:" + r.client.daemonEndpoint
	}
	return sha256.Sum256([]byte(endpoint))
}

func canonicalHash(hash string) (string, error) {
	if len(hash) != 64 {
		return "", errors.New("canonical evidence returned invalid block hash length")
	}
	if _, err := hex.DecodeString(hash); err != nil {
		return "", errors.New("canonical evidence returned malformed block hash")
	}
	return strings.ToLower(hash), nil
}

func (r *CanonicalEvidenceReader) TipContext(ctx context.Context) (int64, string, error) {
	if r.direct {
		var info daemonGetInfoResp
		if err := r.client.daemonRPCContext(ctx, "get_info", struct{}{}, &info); err != nil {
			return 0, "", err
		}
		if info.Height <= 0 {
			return 0, "", errors.New("canonical daemon returned invalid height")
		}
		hash, err := canonicalHash(info.TopBlockHash)
		return info.Height - 1, hash, err
	}
	var info ChainHeightResp
	if err := r.client.callGetContext(ctx, r.client.chainHeightPath, &info); err != nil {
		return 0, "", err
	}
	if info.Height < 0 {
		return 0, "", errors.New("canonical sidecar returned invalid height")
	}
	block, err := r.BlockAtTipContext(ctx, info.Height, info.Height)
	if err != nil {
		return 0, "", err
	}
	return info.Height, block.Hash, nil
}

func (r *CanonicalEvidenceReader) BlockAtTipContext(ctx context.Context, height, tipHeight int64) (ChainBlock, error) {
	if height < 0 || height > tipHeight {
		return ChainBlock{}, fmt.Errorf("%w: requested block exceeds verified tip", ErrUnavailableBlock)
	}
	var block ChainBlock
	if r.direct {
		var out daemonGetBlockResp
		if err := r.client.daemonRPCContext(ctx, "get_block", daemonGetBlockParams{Height: height}, &out); err != nil {
			return block, err
		}
		block = ChainBlock{Height: out.BlockHeader.Height, Hash: out.BlockHeader.Hash, PreviousHash: out.BlockHeader.PrevHash, TxHashes: out.TxHashes, Reward: out.BlockHeader.Reward}
	} else {
		var out ChainBlockResp
		if err := r.client.callGetContext(ctx, fmt.Sprintf("%s/%d", r.client.chainBlockPath, height), &out); err != nil {
			return block, err
		}
		block = ChainBlock(out)
	}
	if block.Height != height {
		return ChainBlock{}, errors.New("canonical evidence returned another block height")
	}
	hash, err := canonicalHash(block.Hash)
	if err != nil {
		return ChainBlock{}, err
	}
	block.Hash = hash
	return block, nil
}
