package replay

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
)

// Source serves the raw history a whole-block replay needs. Nothing it returns is
// trusted: every answer is checked in verify.go against a hash this build computed
// itself, so an RPC endpoint and a committed fixture go through exactly the same
// checks, and a lying endpoint shows up as "could not check", never as a verdict.
type Source interface {
	// RawBlock is the block's canonical RLP encoding (debug_getRawBlock).
	RawBlock(ctx context.Context, number uint64) ([]byte, error)
	// Headers returns the headers from..to inclusive, ascending.
	Headers(ctx context.Context, from, to uint64) ([]*types.Header, error)
	// Proofs returns an eth_getProof answer per request, against the state of block.
	Proofs(ctx context.Context, block common.Hash, reqs []ProofRequest) ([]*AccountProof, error)
	// Code returns the contract code with the given hash, as held by addr at block.
	Code(ctx context.Context, block common.Hash, addr common.Address, codeHash common.Hash) ([]byte, error)
	// Receipts is the block's eth_getBlockReceipts answer, verbatim.
	Receipts(ctx context.Context, number uint64) (json.RawMessage, error)
	// TouchHints lists the accounts and slots the chain's own execution of the block
	// read (prestateTracer). Only used to prefetch in batches and to widen the
	// post-state comparison: values never come from here.
	TouchHints(ctx context.Context, number uint64) (map[common.Address][]common.Hash, error)
	// Snapshot returns an exported Parlia snapshot for the given block hash, when the
	// source carries one (fixtures). ok is false for a live endpoint, in which case
	// the snapshot is derived locally from headers.
	Snapshot(hash common.Hash) (blob []byte, ok bool)
}

// ProofRequest is one eth_getProof query.
type ProofRequest struct {
	Address common.Address
	Slots   []common.Hash
}

// AccountProof is the part of an eth_getProof answer replay uses: the raw nodes.
// The decoded balance/nonce/storage fields of the answer are ignored; values are
// taken only from the proven trie leaves.
type AccountProof struct {
	Address      common.Address  `json:"address"`
	AccountProof []hexutil.Bytes `json:"accountProof"`
	StorageProof []StorageProof  `json:"storageProof"`
}

// StorageProof is one storage slot's proof.
type StorageProof struct {
	Key   common.Hash     `json:"key"`
	Proof []hexutil.Bytes `json:"proof"`
}

// ---------------------------------------------------------------------------
// RPC source
// ---------------------------------------------------------------------------

// RPCSource reads history from a JSON-RPC endpoint. It needs eth_getProof for
// historical blocks, debug_getRawBlock and, optionally, debug_traceBlockByNumber
// with the prestateTracer. No parlia namespace and no debug_dbGet.
type RPCSource struct {
	client *rpc.Client

	// Batch sizes; a public endpoint caps batch length.
	HeaderBatch int
	ProofBatch  int

	// snapshots, when set, is served by Snapshot. Only tests set it: over a live
	// endpoint the snapshot is always derived locally.
	snapshots map[common.Hash][]byte

	mu    sync.Mutex
	calls int // RPC round trips, for sizing sweeps
}

// NewRPCSource wraps an RPC client.
func NewRPCSource(client *rpc.Client) *RPCSource {
	return &RPCSource{client: client, HeaderBatch: 100, ProofBatch: 25}
}

// WithSnapshots makes the source serve exported snapshots, as a fixture would.
// It exists so a test can drive the RPC path end to end from a fixture that
// carries a snapshot instead of a full epoch of headers.
func (s *RPCSource) WithSnapshots(snaps map[common.Hash][]byte) *RPCSource {
	s.snapshots = snaps
	return s
}

// Calls reports how many RPC round trips (a batch counts once) have been made.
func (s *RPCSource) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *RPCSource) count() {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
}

// Retry runs fn a few times. Public endpoints drop the occasional connection; a
// JSON-RPC error is the endpoint answering, so it is not retried.
func Retry(ctx context.Context, fn func() error) error {
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err = fn(); err == nil {
			return nil
		}
		var rpcErr rpc.Error
		if errors.As(err, &rpcErr) {
			return err
		}
	}
	return err
}

func (s *RPCSource) call(ctx context.Context, result interface{}, method string, args ...interface{}) error {
	return Retry(ctx, func() error {
		s.count()
		return s.client.CallContext(ctx, result, method, args...)
	})
}

func (s *RPCSource) batch(ctx context.Context, elems []rpc.BatchElem) error {
	err := Retry(ctx, func() error {
		s.count()
		for i := range elems {
			elems[i].Error = nil
		}
		return s.client.BatchCallContext(ctx, elems)
	})
	if err != nil {
		return err
	}
	for _, e := range elems {
		if e.Error != nil {
			return fmt.Errorf("%s %v: %w", e.Method, e.Args, e.Error)
		}
	}
	return nil
}

func (s *RPCSource) RawBlock(ctx context.Context, number uint64) ([]byte, error) {
	var raw hexutil.Bytes
	if err := s.call(ctx, &raw, "debug_getRawBlock", hexutil.Uint64(number)); err != nil {
		return nil, fmt.Errorf("debug_getRawBlock %d: %w", number, err)
	}
	return raw, nil
}

func (s *RPCSource) Headers(ctx context.Context, from, to uint64) ([]*types.Header, error) {
	if to < from {
		return nil, nil
	}
	out := make([]*types.Header, 0, to-from+1)
	for start := from; start <= to; start += uint64(s.HeaderBatch) {
		end := min(start+uint64(s.HeaderBatch)-1, to)
		elems := make([]rpc.BatchElem, 0, end-start+1)
		results := make([]*types.Header, end-start+1)
		for n := start; n <= end; n++ {
			elems = append(elems, rpc.BatchElem{
				Method: "eth_getHeaderByNumber",
				Args:   []interface{}{hexutil.Uint64(n)},
				Result: &results[n-start],
			})
		}
		if err := s.batch(ctx, elems); err != nil {
			return nil, err
		}
		for i, h := range results {
			if h == nil {
				return nil, fmt.Errorf("header %d not found", start+uint64(i))
			}
		}
		out = append(out, results...)
	}
	return out, nil
}

// rpcProof is eth_getProof's answer; storage keys come back in whatever form they
// were sent, so they are parsed leniently.
type rpcProof struct {
	Address      common.Address  `json:"address"`
	AccountProof []hexutil.Bytes `json:"accountProof"`
	StorageProof []struct {
		Key   string          `json:"key"`
		Proof []hexutil.Bytes `json:"proof"`
	} `json:"storageProof"`
}

func (s *RPCSource) Proofs(ctx context.Context, block common.Hash, reqs []ProofRequest) ([]*AccountProof, error) {
	out := make([]*AccountProof, 0, len(reqs))
	for start := 0; start < len(reqs); start += s.ProofBatch {
		end := min(start+s.ProofBatch, len(reqs))
		elems := make([]rpc.BatchElem, 0, end-start)
		results := make([]*rpcProof, end-start)
		for i, req := range reqs[start:end] {
			keys := make([]string, len(req.Slots))
			for j, slot := range req.Slots {
				keys[j] = slot.Hex()
			}
			elems = append(elems, rpc.BatchElem{
				Method: "eth_getProof",
				Args:   []interface{}{req.Address, keys, rpc.BlockNumberOrHashWithHash(block, false)},
				Result: &results[i],
			})
		}
		if err := s.batch(ctx, elems); err != nil {
			return nil, err
		}
		for i, r := range results {
			req := reqs[start+i]
			if r == nil {
				return nil, fmt.Errorf("eth_getProof %s: empty answer", req.Address)
			}
			p := &AccountProof{Address: req.Address, AccountProof: r.AccountProof}
			for _, sp := range r.StorageProof {
				key, err := decodeStorageKey(sp.Key)
				if err != nil {
					return nil, fmt.Errorf("eth_getProof %s: bad storage key %q", req.Address, sp.Key)
				}
				p.StorageProof = append(p.StorageProof, StorageProof{Key: common.BytesToHash(key), Proof: sp.Proof})
			}
			out = append(out, p)
		}
	}
	return out, nil
}

// decodeStorageKey parses a storage key as eth_getProof echoes it. Some endpoints
// strip leading zeros, leaving an odd number of hex digits.
func decodeStorageKey(key string) ([]byte, error) {
	b, err := hexutil.Decode(key)
	if err != nil && strings.HasPrefix(key, "0x") {
		b, err = hexutil.Decode("0x0" + key[2:])
	}
	return b, err
}

func (s *RPCSource) Code(ctx context.Context, block common.Hash, addr common.Address, _ common.Hash) ([]byte, error) {
	var code hexutil.Bytes
	if err := s.call(ctx, &code, "eth_getCode", addr, rpc.BlockNumberOrHashWithHash(block, false)); err != nil {
		return nil, fmt.Errorf("eth_getCode %s: %w", addr, err)
	}
	return code, nil
}

func (s *RPCSource) Receipts(ctx context.Context, number uint64) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := s.call(ctx, &raw, "eth_getBlockReceipts", hexutil.Uint64(number)); err != nil {
		return nil, fmt.Errorf("eth_getBlockReceipts %d: %w", number, err)
	}
	return raw, nil
}

func (s *RPCSource) TouchHints(ctx context.Context, number uint64) (map[common.Address][]common.Hash, error) {
	var traces []struct {
		Result map[common.Address]struct {
			Storage map[common.Hash]common.Hash `json:"storage"`
		} `json:"result"`
	}
	cfg := map[string]interface{}{
		"tracer":       "prestateTracer",
		"tracerConfig": map[string]interface{}{"disableCode": true},
	}
	if err := s.call(ctx, &traces, "debug_traceBlockByNumber", hexutil.Uint64(number), cfg); err != nil {
		return nil, fmt.Errorf("debug_traceBlockByNumber %d: %w", number, err)
	}
	hints := make(map[common.Address][]common.Hash)
	for _, tr := range traces {
		for addr, acct := range tr.Result {
			hints[addr] = append(hints[addr], sortedKeys(acct.Storage)...)
		}
	}
	for addr, slots := range hints {
		hints[addr] = dedupHashes(slots)
	}
	return hints, nil
}

func (s *RPCSource) Snapshot(hash common.Hash) ([]byte, bool) {
	blob, ok := s.snapshots[hash]
	return blob, ok
}

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

// FullFixture is everything a whole-block replay of one block read, so the block
// can be re-checked offline in go test. It is replayed through the same
// verification as a live endpoint (see FixtureSource); the one thing it does
// differently is carry the Parlia snapshot at the parent, exported by this code at
// capture time, instead of the epoch of headers it was derived from.
type FullFixture struct {
	Comment string `json:"comment,omitempty"`
	Genesis string `json:"genesis"`
	Number  uint64 `json:"number"`

	// Expect is the verdict the fixture pins: "match" or "mismatch". ExpectDiffs
	// lists diff kinds (see Diff.Kind) that must be reported; for a match it is
	// empty. A build that fixes the block flips Expect and clears ExpectDiffs.
	Expect      string   `json:"expect"`
	ExpectDiffs []string `json:"expectDiffs,omitempty"`

	GenesisHeader hexutil.Bytes                    `json:"genesisHeader"` // header 0, RLP
	Headers       []hexutil.Bytes                  `json:"headers"`       // RLP, ascending, ending at Number
	Snapshot      json.RawMessage                  `json:"snapshot"`      // Parlia snapshot at Number-1
	Block         hexutil.Bytes                    `json:"block"`         // RLP
	Receipts      json.RawMessage                  `json:"receipts"`
	Hints         map[common.Address][]common.Hash `json:"hints,omitempty"`
	Proofs        []FixtureProofs                  `json:"proofs"`
	Codes         []hexutil.Bytes                  `json:"codes,omitempty"`
}

// FixtureProofs is every proof fetched against one block's state.
type FixtureProofs struct {
	Block    common.Hash     `json:"block"`
	Accounts []*AccountProof `json:"accounts"`
}

// LoadFullFixture reads a fixture, gzipped or not.
func LoadFullFixture(path string) (*FullFixture, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(raw) > 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		if raw, err = io.ReadAll(zr); err != nil {
			return nil, err
		}
	}
	f := new(FullFixture)
	if err := json.Unmarshal(raw, f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return f, nil
}

// Save writes the fixture gzipped.
func (f *FullFixture) Save(path string) error {
	raw, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if _, err := zw.Write(append(raw, '\n')); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

// FixtureSource serves a FullFixture as a Source. Proofs are answered per account
// and per slot, so a replay that reads the same keys in a different order — or a
// subset of them, as a fixed build may — is still served; a key the fixture never
// captured is an error, which the replay reports as "could not check".
type FixtureSource struct {
	f       *FullFixture
	headers map[uint64]*types.Header
	genesis *types.Header
	proofs  map[common.Hash]map[common.Address]*storedProof
	codes   map[common.Hash][]byte
}

type storedProof struct {
	account []hexutil.Bytes
	slots   map[common.Hash][]hexutil.Bytes
}

// NewFixtureSource indexes a fixture. It only decodes; nothing is verified here.
func NewFixtureSource(f *FullFixture) (*FixtureSource, error) {
	s := &FixtureSource{
		f:       f,
		headers: make(map[uint64]*types.Header),
		proofs:  make(map[common.Hash]map[common.Address]*storedProof),
		codes:   make(map[common.Hash][]byte),
	}
	decode := func(raw []byte) (*types.Header, error) {
		h := new(types.Header)
		if err := rlp.DecodeBytes(raw, h); err != nil {
			return nil, err
		}
		return h, nil
	}
	var err error
	if s.genesis, err = decode(f.GenesisHeader); err != nil {
		return nil, fmt.Errorf("genesis header: %w", err)
	}
	for i, raw := range f.Headers {
		h, err := decode(raw)
		if err != nil {
			return nil, fmt.Errorf("header %d: %w", i, err)
		}
		s.headers[h.Number.Uint64()] = h
	}
	for _, group := range f.Proofs {
		accounts := s.proofs[group.Block]
		if accounts == nil {
			accounts = make(map[common.Address]*storedProof)
			s.proofs[group.Block] = accounts
		}
		for _, p := range group.Accounts {
			sp := accounts[p.Address]
			if sp == nil {
				sp = &storedProof{account: p.AccountProof, slots: make(map[common.Hash][]hexutil.Bytes)}
				accounts[p.Address] = sp
			}
			for _, slot := range p.StorageProof {
				sp.slots[slot.Key] = slot.Proof
			}
		}
	}
	for _, code := range f.Codes {
		s.codes[hashOf(code)] = code
	}
	return s, nil
}

func (s *FixtureSource) RawBlock(_ context.Context, number uint64) ([]byte, error) {
	if number != s.f.Number {
		return nil, fmt.Errorf("fixture holds block %d, not %d", s.f.Number, number)
	}
	return s.f.Block, nil
}

func (s *FixtureSource) Headers(_ context.Context, from, to uint64) ([]*types.Header, error) {
	var out []*types.Header
	for n := from; n <= to; n++ {
		h := s.headers[n]
		if n == 0 {
			h = s.genesis
		}
		if h == nil {
			return nil, fmt.Errorf("fixture has no header %d", n)
		}
		out = append(out, h)
	}
	return out, nil
}

func (s *FixtureSource) Proofs(_ context.Context, block common.Hash, reqs []ProofRequest) ([]*AccountProof, error) {
	out := make([]*AccountProof, 0, len(reqs))
	for _, req := range reqs {
		sp := s.proofs[block][req.Address]
		if sp == nil {
			return nil, fmt.Errorf("fixture has no proof of %s at %s", req.Address, block)
		}
		p := &AccountProof{Address: req.Address, AccountProof: sp.account}
		for _, slot := range req.Slots {
			proof, ok := sp.slots[slot]
			if !ok {
				return nil, fmt.Errorf("fixture has no proof of %s slot %s at %s", req.Address, slot, block)
			}
			p.StorageProof = append(p.StorageProof, StorageProof{Key: slot, Proof: proof})
		}
		out = append(out, p)
	}
	return out, nil
}

func (s *FixtureSource) Code(_ context.Context, _ common.Hash, addr common.Address, codeHash common.Hash) ([]byte, error) {
	code, ok := s.codes[codeHash]
	if !ok {
		return nil, fmt.Errorf("fixture has no code %s for %s", codeHash, addr)
	}
	return code, nil
}

func (s *FixtureSource) Receipts(_ context.Context, number uint64) (json.RawMessage, error) {
	if number != s.f.Number {
		return nil, fmt.Errorf("fixture holds receipts of block %d, not %d", s.f.Number, number)
	}
	return s.f.Receipts, nil
}

func (s *FixtureSource) TouchHints(_ context.Context, number uint64) (map[common.Address][]common.Hash, error) {
	if number != s.f.Number {
		return nil, fmt.Errorf("fixture holds hints of block %d, not %d", s.f.Number, number)
	}
	return s.f.Hints, nil
}

func (s *FixtureSource) Snapshot(hash common.Hash) ([]byte, bool) {
	if len(s.f.Snapshot) == 0 {
		return nil, false
	}
	var probe struct {
		Hash common.Hash `json:"hash"`
	}
	if json.Unmarshal(s.f.Snapshot, &probe) != nil || probe.Hash != hash {
		return nil, false
	}
	return s.f.Snapshot, true
}

// ---------------------------------------------------------------------------
// Recording
// ---------------------------------------------------------------------------

// recorder wraps a Source and keeps everything block-specific it serves, so a
// check can be saved as a FullFixture. Headers and the snapshot are added by the
// checker afterwards: they come from its shared cache rather than from this block.
type recorder struct {
	Source
	mu       sync.Mutex
	block    []byte
	receipts json.RawMessage
	hints    map[common.Address][]common.Hash
	proofs   map[common.Hash]map[common.Address]*AccountProof
	codes    map[common.Hash][]byte
}

func newRecorder(inner Source) *recorder {
	return &recorder{
		Source: inner,
		proofs: make(map[common.Hash]map[common.Address]*AccountProof),
		codes:  make(map[common.Hash][]byte),
	}
}

func (r *recorder) RawBlock(ctx context.Context, number uint64) ([]byte, error) {
	raw, err := r.Source.RawBlock(ctx, number)
	if err == nil {
		r.mu.Lock()
		r.block = raw
		r.mu.Unlock()
	}
	return raw, err
}

func (r *recorder) Receipts(ctx context.Context, number uint64) (json.RawMessage, error) {
	raw, err := r.Source.Receipts(ctx, number)
	if err == nil {
		r.mu.Lock()
		r.receipts = raw
		r.mu.Unlock()
	}
	return raw, err
}

func (r *recorder) TouchHints(ctx context.Context, number uint64) (map[common.Address][]common.Hash, error) {
	hints, err := r.Source.TouchHints(ctx, number)
	if err == nil {
		r.mu.Lock()
		r.hints = hints
		r.mu.Unlock()
	}
	return hints, err
}

func (r *recorder) Proofs(ctx context.Context, block common.Hash, reqs []ProofRequest) ([]*AccountProof, error) {
	proofs, err := r.Source.Proofs(ctx, block, reqs)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	accounts := r.proofs[block]
	if accounts == nil {
		accounts = make(map[common.Address]*AccountProof)
		r.proofs[block] = accounts
	}
	for _, p := range proofs {
		have := accounts[p.Address]
		if have == nil {
			have = &AccountProof{Address: p.Address, AccountProof: p.AccountProof}
			accounts[p.Address] = have
		}
		seen := make(map[common.Hash]bool, len(have.StorageProof))
		for _, sp := range have.StorageProof {
			seen[sp.Key] = true
		}
		for _, sp := range p.StorageProof {
			if !seen[sp.Key] {
				have.StorageProof = append(have.StorageProof, sp)
				seen[sp.Key] = true
			}
		}
	}
	return proofs, nil
}

func (r *recorder) Code(ctx context.Context, block common.Hash, addr common.Address, codeHash common.Hash) ([]byte, error) {
	code, err := r.Source.Code(ctx, block, addr, codeHash)
	if err == nil {
		r.noteCode(code)
	}
	return code, err
}

func (r *recorder) noteCode(code []byte) {
	r.mu.Lock()
	r.codes[hashOf(code)] = code
	r.mu.Unlock()
}

// fill copies what was recorded into f, in a deterministic order.
func (r *recorder) fill(f *FullFixture) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f.Block = r.block
	f.Receipts = r.receipts
	f.Hints = r.hints
	for _, block := range sortedKeys(r.proofs) {
		group := FixtureProofs{Block: block}
		accounts := r.proofs[block]
		for _, addr := range sortedKeys(accounts) {
			group.Accounts = append(group.Accounts, accounts[addr])
		}
		f.Proofs = append(f.Proofs, group)
	}
	for _, h := range sortedKeys(r.codes) {
		f.Codes = append(f.Codes, r.codes[h])
	}
}
