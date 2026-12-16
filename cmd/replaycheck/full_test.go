package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/internal/replay"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/stretchr/testify/require"
)

// fixtureEndpoint serves a whole-block fixture over JSON-RPC with the method
// names and shapes a real endpoint uses, so the test drives replaycheck --full
// through its real RPC client, batching and decoding.
type fixtureEndpoint struct {
	f   *replay.FullFixture
	src *replay.FixtureSource
}

type web3API struct{}

func (web3API) ClientVersion() string { return "fixture/v0" }

type ethAPI struct{ e *fixtureEndpoint }

func (a ethAPI) ChainId() *hexutil.Big       { return (*hexutil.Big)(big.NewInt(88882)) }
func (a ethAPI) BlockNumber() hexutil.Uint64 { return hexutil.Uint64(a.e.f.Number) }
func (a ethAPI) GetHeaderByNumber(n hexutil.Uint64) (*types.Header, error) {
	hs, err := a.e.src.Headers(context.Background(), uint64(n), uint64(n))
	if err != nil {
		return nil, err
	}
	return hs[0], nil
}
func (a ethAPI) GetBlockReceipts(n hexutil.Uint64) (json.RawMessage, error) {
	return a.e.src.Receipts(context.Background(), uint64(n))
}
func (a ethAPI) GetCode(addr common.Address, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	hash, ok := at.Hash()
	if !ok {
		return nil, errors.New("fixture endpoint answers eth_getCode by block hash only")
	}
	// Find the account's code hash from its proof at that block, then the blob.
	proofs, err := a.e.src.Proofs(context.Background(), hash, []replay.ProofRequest{{Address: addr}})
	if err != nil {
		return nil, err
	}
	nodes := rawdb.NewMemoryDatabase()
	for _, n := range proofs[0].AccountProof {
		rawdb.WriteLegacyTrieNode(nodes, crypto.Keccak256Hash(n), n)
	}
	root := crypto.Keccak256Hash(proofs[0].AccountProof[0])
	leaf, err := trie.VerifyProof(root, crypto.Keccak256(addr.Bytes()), nodes)
	if err != nil || leaf == nil {
		return nil, errors.New("no such account")
	}
	var acct types.StateAccount
	if err := rlp.DecodeBytes(leaf, &acct); err != nil {
		return nil, err
	}
	return a.e.src.Code(context.Background(), hash, addr, common.BytesToHash(acct.CodeHash))
}
func (a ethAPI) GetProof(addr common.Address, keys []string, at rpc.BlockNumberOrHash) (map[string]interface{}, error) {
	hash, ok := at.Hash()
	if !ok {
		return nil, errors.New("fixture endpoint answers eth_getProof by block hash only")
	}
	slots := make([]common.Hash, len(keys))
	for i, k := range keys {
		slots[i] = common.HexToHash(k)
	}
	proofs, err := a.e.src.Proofs(context.Background(), hash, []replay.ProofRequest{{Address: addr, Slots: slots}})
	if err != nil {
		return nil, err
	}
	storage := make([]map[string]interface{}, 0, len(proofs[0].StorageProof))
	for _, sp := range proofs[0].StorageProof {
		storage = append(storage, map[string]interface{}{"key": sp.Key.Hex(), "value": "0x0", "proof": sp.Proof})
	}
	return map[string]interface{}{"address": addr, "accountProof": proofs[0].AccountProof, "storageProof": storage}, nil
}

type debugAPI struct{ e *fixtureEndpoint }

func (a debugAPI) GetRawBlock(n hexutil.Uint64) (hexutil.Bytes, error) {
	return a.e.src.RawBlock(context.Background(), uint64(n))
}
func (a debugAPI) TraceBlockByNumber(n hexutil.Uint64, _ map[string]interface{}) ([]interface{}, error) {
	hints, err := a.e.src.TouchHints(context.Background(), uint64(n))
	if err != nil {
		return nil, err
	}
	result := map[common.Address]interface{}{}
	for addr, slots := range hints {
		storage := map[common.Hash]common.Hash{}
		for _, s := range slots {
			storage[s] = common.Hash{}
		}
		result[addr] = map[string]interface{}{"storage": storage}
	}
	return []interface{}{map[string]interface{}{"result": result}}, nil
}

// serveFixture starts the endpoint and returns its URL and the snapshot the
// fixture carries, keyed as RPCSource.WithSnapshots expects.
func serveFixture(t *testing.T, f *replay.FullFixture) (string, map[common.Hash][]byte) {
	t.Helper()
	src, err := replay.NewFixtureSource(f)
	require.NoError(t, err)
	e := &fixtureEndpoint{f: f, src: src}
	srv := rpc.NewServer()
	require.NoError(t, srv.RegisterName("web3", web3API{}))
	require.NoError(t, srv.RegisterName("eth", ethAPI{e}))
	require.NoError(t, srv.RegisterName("debug", debugAPI{e}))
	httpSrv := httptest.NewServer(srv)
	t.Cleanup(func() { httpSrv.Close(); srv.Stop() })

	parent := new(types.Header)
	require.NoError(t, rlp.DecodeBytes(f.Headers[len(f.Headers)-2], parent))
	return httpSrv.URL, map[common.Hash][]byte{parent.Hash(): f.Snapshot}
}

func runFixture(t *testing.T, f *replay.FullFixture) (int, string) {
	t.Helper()
	return runFixtureOpts(t, f, nil)
}

// runFixtureOpts is runFixture with tweak applied to the options (nil for none).
func runFixtureOpts(t *testing.T, f *replay.FullFixture, tweak func(*options)) (int, string) {
	t.Helper()
	url, snaps := serveFixture(t, f)
	var blocks blockList
	require.NoError(t, blocks.Set(strconv.FormatUint(f.Number, 10)))
	var out bytes.Buffer
	opts := options{
		rpcURL:        url,
		blocks:        blocks,
		full:          true,
		workers:       1,
		testSnapshots: snaps,
	}
	if tweak != nil {
		tweak(&opts)
	}
	code := runFull(context.Background(), opts, &out)
	return code, out.String()
}

// TestFullEndToEnd drives replaycheck --full over HTTP against fixtures and checks
// the exit codes: 0 for a matching block, 1 for a mismatch, 2 when the endpoint
// serves data that does not verify.
func TestFullEndToEnd(t *testing.T) {
	load := func(t *testing.T, name string) *replay.FullFixture {
		f, err := replay.LoadFullFixture("../../internal/replay/testdata/full/" + name)
		require.NoError(t, err)
		return f
	}
	t.Run("match", func(t *testing.T) {
		code, out := runFixture(t, load(t, "spicy_14670000.json.gz"))
		require.Equal(t, exitMatch, code, out)
		require.Contains(t, out, "OK: this build reproduces all 1 block(s) exactly")
	})
	// The mismatch cases replay spicy 25,167,796 with the Dragon8Fix epoch moved
	// (see replay.MovedDragon8FixEpochConfig).
	movedEpoch := func(o *options) { o.testConfig = replay.MovedDragon8FixEpochConfig() }
	t.Run("mismatch", func(t *testing.T) {
		code, out := runFixtureOpts(t, load(t, "spicy_25167796.json.gz"), movedEpoch)
		require.Equal(t, exitMismatch, code, out)
		require.Contains(t, out, "Finalize rejects the block: the Tokenomics deposit")
		require.Regexp(t, `\n\s+inflationPct\s+72043432957447300\s+87961192355797800`, out)
		require.NotContains(t, out, "systx.deposit.inflationPct", "raw kinds only with -v")
	})
	t.Run("mismatch verbose", func(t *testing.T) {
		code, out := runFixtureOpts(t, load(t, "spicy_25167796.json.gz"), func(o *options) {
			movedEpoch(o)
			o.verbose = true
		})
		require.Equal(t, exitMismatch, code, out)
		require.Contains(t, out, "systx.deposit.inflationPct: chain 72043432957447300, this build 87961192355797800")
	})
	t.Run("unverifiable", func(t *testing.T) {
		f := load(t, "spicy_14670000.json.gz")
		var receipts []map[string]interface{}
		require.NoError(t, json.Unmarshal(f.Receipts, &receipts))
		receipts[0]["cumulativeGasUsed"] = "0x1"
		f.Receipts, _ = json.Marshal(receipts)
		code, out := runFixture(t, f)
		require.Equal(t, exitUnchecked, code, out)
		require.Contains(t, out, "could not check")
	})
}

func TestRanges(t *testing.T) {
	require.Equal(t, "1-3, 7, 9-10", ranges([]uint64{1, 2, 3, 7, 9, 10}))
	require.Equal(t, "", ranges(nil))
}
