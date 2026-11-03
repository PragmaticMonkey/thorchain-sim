package tss

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/blang/semver"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/hd"
	cKeys "github.com/cosmos/cosmos-sdk/crypto/keyring"
	"github.com/rs/zerolog"
	. "gopkg.in/check.v1"

	"gitlab.com/thorchain/thornode/v3/bifrost/thorclient"
	tssblame "gitlab.com/thorchain/thornode/v3/bifrost/tss/go-tss/blame"
	tsscommon "gitlab.com/thorchain/thornode/v3/bifrost/tss/go-tss/common"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss/go-tss/keygen"
	"gitlab.com/thorchain/thornode/v3/bifrost/tss/go-tss/tss"
	"gitlab.com/thorchain/thornode/v3/cmd"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
	"gitlab.com/thorchain/thornode/v3/config"
	"gitlab.com/thorchain/thornode/v3/x/thorchain"
)

func TestTSSKeyGen(t *testing.T) { TestingT(t) }

type KeyGenTestSuite struct{}

var _ = Suite(&KeyGenTestSuite{})

func (*KeyGenTestSuite) SetUpSuite(c *C) {
	thorchain.SetupConfigForTest()
}

const (
	signerNameForTest     = `jack`
	signerPasswordForTest = `password`
)

func (*KeyGenTestSuite) setupKeysForTest(c *C) string {
	ns := strconv.Itoa(time.Now().Nanosecond())
	thorcliDir := filepath.Join(os.TempDir(), ns, ".thorcli")
	c.Logf("thorcliDir:%s", thorcliDir)
	buf := bytes.NewBufferString(signerPasswordForTest)
	// the library used by keyring is using ReadLine , which expect a new line
	buf.WriteByte('\n')
	buf.WriteString(signerPasswordForTest)
	buf.WriteByte('\n')
	registry := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(registry)
	cdc := codec.NewProtoCodec(registry)
	kb, err := cKeys.New(cosmos.KeyringServiceName(), cKeys.BackendFile, thorcliDir, buf, cdc)
	c.Assert(err, IsNil)
	info, _, err := kb.NewMnemonic(signerNameForTest, cKeys.English, cmd.THORChainHDPath, signerPasswordForTest, hd.Secp256k1)
	c.Assert(err, IsNil)
	c.Logf("name:%s", info.Name)
	return thorcliDir
}

func (kts *KeyGenTestSuite) TestNewTssKenGen(c *C) {
	oldStdIn := os.Stdin
	defer func() {
		os.Stdin = oldStdIn
	}()
	os.Stdin = nil
	folder := kts.setupKeysForTest(c)
	defer func() {
		err := os.RemoveAll(folder)
		c.Assert(err, IsNil)
	}()
	kb, _, err := thorclient.GetKeyringKeybase(folder, signerNameForTest, signerPasswordForTest)
	c.Assert(err, IsNil)
	k := thorclient.NewKeysWithKeybase(kb, signerNameForTest, signerPasswordForTest)
	c.Assert(k, NotNil)
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		c.Logf("requestUri:%s", req.RequestURI)
	}))
	b, err := thorclient.NewThorchainBridge(config.BifrostClientConfiguration{
		ChainID:      "thorchain",
		ChainHost:    server.Listener.Addr().String(),
		SignerName:   "bob",
		SignerPasswd: "password",
	}, nil, k)
	c.Assert(err, IsNil)
	kg, err := NewTssKeyGen(k, nil, b)
	c.Assert(err, IsNil)
	c.Assert(kg, NotNil)
}

// Embed the existing server contract; only the keygen entry point is exercised.
type mockKeygenServer struct {
	tss.Server
	responses []keygen.Response
	err       error
}

func (m mockKeygenServer) KeygenAllAlgo(keygen.Request) ([]keygen.Response, error) {
	return m.responses, m.err
}

func TestGenerateNewKeyPreservesFailureThroughLogging(t *testing.T) {
	thorchain.SetupConfigForTest()
	member := thorchain.GetRandomPubKey()
	cause := errors.New("original DKG failure")
	for _, test := range []struct {
		name    string
		pubkeys []string
	}{
		{"valid blame", []string{member.String()}},
		{"invalid blame", []string{"invalid-pubkey"}},
		{"address conversion failure", []string{""}},
		{"invalid followed by valid blame", []string{"invalid-pubkey", member.String()}},
	} {
		for _, serverErr := range []error{cause, nil} {
			path := "server failure"
			if serverErr == nil {
				path = "response failure"
			}
			t.Run(test.name+"/"+path, func(t *testing.T) {
				nodes := make([]tssblame.Node, len(test.pubkeys))
				for i, pubkey := range test.pubkeys {
					nodes[i].Pubkey = pubkey
				}
				var logs bytes.Buffer
				kg := KeyGen{
					logger: zerolog.New(&logs),
					bridge: &mockBridgeForKeysign{version: semver.MustParse("3.20.0")},
					server: mockKeygenServer{
						responses: []keygen.Response{{
							Algo: common.SigningAlgoSecp256k1, Status: tsscommon.Fail,
							Blame: tssblame.NewBlame(cause.Error(), nodes),
						}},
						err: serverErr,
					},
				}
				pk, blame, err := kg.GenerateNewKey(100, common.PubKeys{member})
				want := "fail to keygen: individual algorithm failures"
				if serverErr != nil {
					want = "fail to keygen: " + cause.Error()
					if !errors.Is(err, cause) {
						t.Fatalf("logging replaced the original failure: %v", err)
					}
				}
				if err == nil || err.Error() != want {
					t.Fatalf("error=%v want=%s", err, want)
				}
				if pk != common.EmptyPubKeySet || len(blame) != 1 || blame[0].FailReason != cause.Error() || len(blame[0].BlameNodes) != len(nodes) {
					t.Fatal("logging changed the failed result")
				}
				for i, node := range blame[0].BlameNodes {
					if node.Pubkey != test.pubkeys[i] {
						t.Fatal("logging changed the blame evidence")
					}
				}
				if !bytes.Contains(logs.Bytes(), []byte("tss keygen results blame")) {
					t.Fatal("failure logging was not exercised")
				}
			})
		}
	}
}
