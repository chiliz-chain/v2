package replay

// Whole-block replay (COR-313). A Checker re-runs a block the way an importing
// node does — engine.VerifyHeader, then core.StateProcessor.Process, whose last
// step is Parlia's Finalize, then the ValidateState comparisons — using the code
// and the fork schedule compiled into this build, over state read from a Source
// and verified against the chain's own roots. It then lists every difference
// rather than stopping at the first.
//
// The verdict comes from the real Process, not a copy of its loop, so what is
// checked is what import runs. The one thing that is reimplemented is the
// body/state comparison of core.BlockValidator, because it needs a
// *core.BlockChain.

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/parlia"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/systemcontracts"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/internal/ethapi"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
)

// blockHashWindow is how many headers below a block the EVM can reach through
// BLOCKHASH; all of them are loaded, and a fixture carries them.
const blockHashWindow = 256

// NewCodeCache returns a code cache that Checkers can share: code is content-
// addressed, so sharing it across blocks and workers is safe.
func NewCodeCache() *lru.Cache[common.Hash, []byte] {
	return lru.NewCache[common.Hash, []byte](4096)
}

// Checker replays blocks of one network. It is not safe for concurrent use; run
// one per worker. Each holds its own Parlia engine, because Parlia.snapshot()
// shares cached snapshots between callers (COR-174) and a shared engine would let
// one block's check depend on another's.
type Checker struct {
	ctx     context.Context
	src     Source
	genesis string
	cfg     *params.ChainConfig

	chainDB ethdb.Database
	chain   *core.HeaderChain
	engine  *parlia.Parlia
	backend *replayBackend
	codes   *lru.Cache[common.Hash, []byte]

	localGenesis  *types.Header // this build's genesis
	remoteGenesis *types.Header // the source's header 0, once preflighted
	loaded        map[uint64]common.Hash

	warm   uint64 // the snapshot at this height is cached in the engine
	warmOK bool

	// Record makes CheckBlock assemble a FullFixture of what it read, left in
	// LastFixture (nil when the block could not be checked).
	Record      bool
	LastFixture *FullFixture
}

var (
	genesisMu     sync.Mutex
	genesisBlocks = map[string]*types.Block{}
)

// GenesisBlock builds (once) the genesis block of an embedded network, so its hash
// can anchor the header chain.
func GenesisBlock(genesis string) (*types.Block, error) {
	genesisMu.Lock()
	defer genesisMu.Unlock()
	if b, ok := genesisBlocks[genesis]; ok {
		return b, nil
	}
	g, err := genesisFor(genesis)
	if err != nil {
		return nil, err
	}
	b := g.ToBlock()
	genesisBlocks[genesis] = b
	return b, nil
}

// NewChecker builds a checker over src. cfg replaces genesis's fork schedule when
// non-nil (tests replay under a changed schedule; pass a copy, never the shared
// embedded config); genesis still supplies the genesis block. codes may be shared
// between checkers; pass nil for a private cache. Create checkers one at a time:
// parlia.New sets a package-level default from the chain config.
func NewChecker(ctx context.Context, src Source, genesis string, cfg *params.ChainConfig, codes *lru.Cache[common.Hash, []byte]) (*Checker, error) {
	if cfg == nil {
		var err error
		if cfg, err = ChainConfig(genesis); err != nil {
			return nil, err
		}
	}
	gblock, err := GenesisBlock(genesis)
	if err != nil {
		return nil, err
	}
	if codes == nil {
		codes = NewCodeCache()
	}
	chainDB := rawdb.NewMemoryDatabase()
	rawdb.WriteHeader(chainDB, gblock.Header())
	rawdb.WriteCanonicalHash(chainDB, gblock.Hash(), 0)

	backend := &replayBackend{cfg: cfg}
	engine := parlia.New(cfg, rawdb.NewMemoryDatabase(), ethapi.NewBlockChainAPI(backend), gblock.Hash())
	backend.engine = engine
	chain, err := core.NewHeaderChain(chainDB, cfg, engine, func() bool { return false })
	if err != nil {
		return nil, err
	}
	backend.chain = chain
	return &Checker{
		ctx:          ctx,
		src:          src,
		genesis:      genesis,
		cfg:          cfg,
		chainDB:      chainDB,
		chain:        chain,
		engine:       engine,
		backend:      backend,
		codes:        codes,
		localGenesis: gblock.Header(),
		loaded:       map[uint64]common.Hash{0: gblock.Hash()},
	}, nil
}

// Preflight checks that the source serves this build's network — its header 0
// must be this build's embedded genesis — and, when probe is non-zero, that it
// answers eth_getProof for that (historical) block with a proof that verifies
// against the block's state root.
func (c *Checker) Preflight(probe uint64) error {
	hs, err := c.src.Headers(c.ctx, 0, 0)
	if err != nil {
		return fmt.Errorf("fetch genesis header: %w", err)
	}
	if len(hs) != 1 || hs[0].Hash() != c.localGenesis.Hash() {
		got := common.Hash{}
		if len(hs) == 1 {
			got = hs[0].Hash()
		}
		return fmt.Errorf("source's genesis is %s, this build's %s genesis is %s", got, c.genesis, c.localGenesis.Hash())
	}
	c.remoteGenesis = hs[0]
	if probe == 0 {
		return nil
	}
	hs, err = c.src.Headers(c.ctx, probe, probe)
	if err != nil {
		return fmt.Errorf("fetch header %d: %w", probe, err)
	}
	r := newRemoteReader(c.ctx, c.src, rawdb.NewMemoryDatabase(), c.codes, hs[0].Hash(), hs[0].Root)
	validatorSet := common.HexToAddress(systemcontracts.ValidatorContract)
	if _, err := r.Account(validatorSet); err != nil {
		return fmt.Errorf("eth_getProof at block %d (the endpoint must serve historical proofs): %w", probe, err)
	}
	return nil
}

// ensureHeaders loads the headers from..to that are not loaded yet, checking that
// every fetched run links internally and to its loaded neighbours.
func (c *Checker) ensureHeaders(from, to uint64) error {
	if from == 0 {
		from = 1
	}
	for n := from; n <= to; {
		if _, ok := c.loaded[n]; ok {
			n++
			continue
		}
		end := n
		for end+1 <= to {
			if _, ok := c.loaded[end+1]; ok {
				break
			}
			end++
		}
		run, err := c.src.Headers(c.ctx, n, end)
		if err != nil {
			return fmt.Errorf("headers %d-%d: %v", n, end, err)
		}
		if uint64(len(run)) != end-n+1 || run[0].Number.Uint64() != n {
			return fmt.Errorf("asked for headers %d-%d, got %d", n, end, len(run))
		}
		if err := verifyLinked(run); err != nil {
			return err
		}
		if below, ok := c.loaded[n-1]; ok && run[0].ParentHash != below {
			return fmt.Errorf("header %d does not link to loaded header %d", n, n-1)
		}
		if above, ok := c.loaded[end+1]; ok {
			if h := c.chain.GetHeader(above, end+1); h == nil || h.ParentHash != run[len(run)-1].Hash() {
				return fmt.Errorf("loaded header %d does not link to header %d", end+1, end)
			}
		}
		for _, h := range run {
			rawdb.WriteHeader(c.chainDB, h)
			rawdb.WriteCanonicalHash(c.chainDB, h.Hash(), h.Number.Uint64())
			c.loaded[h.Number.Uint64()] = h.Hash()
		}
		n = end + 1
	}
	return nil
}

// pruneHeaders drops loaded headers that no later check of a block above n can
// need, so that a long sweep holds a bounded window rather than every header it
// ever walked. What stays: the BLOCKHASH window below n, and everything from one
// epoch below the cached snapshot up — the fast path in prepareSnapshot walks from
// the snapshot, and Parlia's apply reaches back at most the miner-history window
// (under one epoch) for the checkpoint header. Pruned headers are simply fetched
// again if a later check wants them.
func (c *Checker) pruneHeaders(n uint64) {
	epoch := c.cfg.Parlia.Epoch
	floor := uint64(0)
	if n > blockHashWindow {
		floor = n - blockHashWindow
	}
	if c.warmOK && c.warm < floor {
		floor = c.warm
	}
	if floor <= epoch {
		return
	}
	floor -= epoch
	// Scanning the map is cheap next to the RPC work of a check, but only bother
	// once the retained window has clearly been exceeded.
	if uint64(len(c.loaded)) <= 2*(epoch+blockHashWindow) {
		return
	}
	for num, hash := range c.loaded {
		if num == 0 || num >= floor {
			continue
		}
		rawdb.DeleteHeader(c.chainDB, hash, num)
		rawdb.DeleteCanonicalHash(c.chainDB, num)
		delete(c.loaded, num)
	}
}

func (c *Checker) header(n uint64) *types.Header { return c.chain.GetHeaderByNumber(n) }

// hashWindowStart is the lowest header BLOCKHASH can reach from block n.
func hashWindowStart(n uint64) uint64 {
	if n > blockHashWindow {
		return n - blockHashWindow
	}
	return 1
}

// prepareSnapshot makes the engine's snapshot at n-1 the one import would have.
//
// With no snapshot to load, it is derived: Parlia has no API for it and none is
// taken from the endpoint. The epoch header E announces the validator set that
// becomes active once the previous set's miner-history window has passed; a
// snapshot is planted just after that switch with E's validators and empty
// Recents, and then Parlia's own apply() walks every header up to n-1 exactly as
// import verifies them one by one. By the time it reaches n-1 more than one full
// Recents window has been replayed, so the planted empty Recents no longer shows.
func (c *Checker) prepareSnapshot(n uint64) error {
	parent := c.header(n - 1)
	if blob, ok := c.src.Snapshot(parent.Hash()); ok {
		if err := c.engine.ImportSnapshot(c.chain, c.header(n), blob); err != nil {
			return fmt.Errorf("import snapshot: %v", err)
		}
		c.warm, c.warmOK = n-1, true
		return nil
	}
	epoch := c.cfg.Parlia.Epoch
	if c.warmOK && c.warm <= n-1 && n-1-c.warm <= epoch {
		if err := c.ensureHeaders(c.warm, n); err != nil {
			return err
		}
		return c.walk(c.warm+2, n)
	}
	turn := uint64(1)
	if c.cfg.IsSnake8(parent.Time) {
		turn = uint64(parlia.Snake8TurnLength)
	}
	epochStart := ((n - 1) / epoch) * epoch
	for {
		// Both epoch headers size the plant, so they are loaded (and link-checked
		// up to n) before either is read, like every other header.
		hasPrev := epochStart >= epoch
		from := epochStart
		if hasPrev {
			from -= epoch
		}
		if err := c.ensureHeaders(from, n); err != nil {
			return err
		}
		vals, err := c.engine.EpochValidators(c.header(epochStart))
		if err != nil {
			return fmt.Errorf("epoch header %d validators: %v", epochStart, err)
		}
		// The switch happens at E + (|previous set|/2+1)*turn - 1, so size the plant
		// with the larger of the two sets to land at or after it.
		largest := len(vals)
		if hasPrev {
			pv, err := c.engine.EpochValidators(c.header(epochStart - epoch))
			if err != nil {
				return fmt.Errorf("epoch header %d validators: %v", epochStart-epoch, err)
			}
			largest = max(largest, len(pv))
		}
		plantAt := epochStart + uint64(largest/2+1)*turn
		window := uint64(len(vals)/2+1)*turn + 1
		if plantAt < epochStart+epoch && plantAt+window <= n-1 {
			at := c.header(plantAt)
			if err := c.engine.SeedCheckpointSnapshot(c.header(epochStart), at, c.cfg.IsSnake8(at.Time)); err != nil {
				return fmt.Errorf("seed snapshot at %d: %v", plantAt, err)
			}
			c.warm, c.warmOK = plantAt, true
			return c.walk(plantAt+2, n)
		}
		if !hasPrev {
			return fmt.Errorf("block %d is too close to genesis to derive a snapshot", n)
		}
		epochStart -= epoch
	}
}

// walk computes the snapshot at h-1 for every header h in from..to, in order.
func (c *Checker) walk(from, to uint64) error {
	for h := from; h <= to; h++ {
		if err := c.engine.WarmSnapshot(c.chain, c.header(h)); err != nil {
			c.warmOK = false
			return fmt.Errorf("derive snapshot at %d: %v", h-1, err)
		}
		c.warm = h - 1
	}
	return nil
}

// CheckBlock replays block n.
func (c *Checker) CheckBlock(n uint64) *BlockReport {
	start := time.Now()
	rep := &BlockReport{Number: n}
	c.LastFixture = nil
	func() {
		// A panic is a replay bug (e.g. Parlia reaching a backend method the
		// replay does not serve), not a verdict; keep a long sweep going.
		defer func() {
			if r := recover(); r != nil {
				rep.Verdict, rep.Reason = VerdictUnchecked, fmt.Sprintf("internal error: %v", r)
				c.warmOK = false
			}
		}()
		c.check(n, rep)
	}()
	c.pruneHeaders(n)
	rep.Elapsed = time.Since(start)
	return rep
}

func (c *Checker) check(n uint64, rep *BlockReport) {
	unchecked := func(err error) {
		rep.Verdict = VerdictUnchecked
		rep.Reason = firstLine(err.Error())
	}
	if n == 0 {
		unchecked(errors.New("the genesis block is not replayed"))
		return
	}
	src := c.src
	var rec *recorder
	if c.Record {
		rec = newRecorder(c.src)
		src = rec
	}

	if err := c.ensureHeaders(hashWindowStart(n), n); err != nil {
		unchecked(err)
		return
	}
	header, parent := c.header(n), c.header(n-1)
	rep.Hash, rep.Coinbase = header.Hash(), header.Coinbase
	if err := c.prepareSnapshot(n); err != nil {
		unchecked(fmt.Errorf("snapshot: %w", err))
		return
	}
	raw, err := src.RawBlock(c.ctx, n)
	if err != nil {
		unchecked(err)
		return
	}
	block, err := decodeBlock(raw, header)
	if err == nil {
		err = verifyBody(block)
	}
	if err != nil {
		unchecked(err)
		return
	}
	rep.Txs = len(block.Transactions())
	rawReceipts, err := src.Receipts(c.ctx, n)
	if err != nil {
		unchecked(err)
		return
	}
	chainReceipts, err := decodeReceipts(rawReceipts, block)
	if err != nil {
		unchecked(err)
		return
	}
	hints, hintsErr := src.TouchHints(c.ctx, n)
	if hintsErr != nil {
		rep.Notes = append(rep.Notes, fmt.Sprintf("no touch hints (%s); the post-state comparison covers only the keys this build touched", firstLine(hintsErr.Error())))
	}

	// Parent state, fetched as the block reads it.
	pool := rawdb.NewMemoryDatabase()
	reader := newRemoteReader(c.ctx, src, pool, c.codes, parent.Hash(), parent.Root)
	_ = reader.Prefetch(hints) // lazy reads retry and latch anything that matters
	c.backend.reset(parent, reader)

	// 1. Header checks, as import runs them before execution.
	if err := c.engine.VerifyHeader(c.chain, header); err != nil {
		rep.Diffs = append(rep.Diffs, Diff{Kind: "header", Where: firstLine(err.Error())})
	}

	// 2. Execution: the real StateProcessor, ending in Parlia's Finalize.
	statedb, err := newState(reader)
	if err != nil {
		unchecked(fmt.Errorf("open parent state: %v", err))
		return
	}
	tracker := newTouchTracker()
	result, procErr := core.NewStateProcessor(c.chain).Process(c.ctx, block, statedb, vm.Config{Tracer: tracker.hooks()})
	if err := c.dataError(reader); err != nil {
		unchecked(err)
		return
	}

	// 3. Compare with the chain.
	postReader := newRemoteReader(c.ctx, src, pool, c.codes, header.Hash(), header.Root)
	if procErr == nil {
		rep.Diffs = append(rep.Diffs, compareReceipts(result.Receipts, chainReceipts)...)
		rep.Diffs = append(rep.Diffs, blockTotals(c.engine, header, result)...)
		keys := mergeKeys(reader.Touched(), tracker.touched(), hints)
		statedb.Finalise(true)
		rep.Diffs = append(rep.Diffs, compareState(statedb, postReader, keys)...)
		root := statedb.IntermediateRoot(true)
		if err := c.dataError(reader); err != nil {
			unchecked(err)
			return
		}
		switch err := statedb.Error(); {
		case err != nil:
			if err := uncomparedState(hintsErr, err, len(rep.Diffs)); err != nil {
				unchecked(err)
				return
			}
			rep.Notes = append(rep.Notes, fmt.Sprintf("state root not computable (%s); the per-key comparison above decides", firstLine(err.Error())))
		case root != header.Root:
			rep.Diffs = append(rep.Diffs, Diff{Kind: "block.stateRoot", Chain: header.Root.Hex(), Ours: root.Hex()})
		}
	} else {
		// Finalize (or a transaction) rejected the block: the verdict stops here,
		// as on import. Report what was rejected, and the receipts produced so far.
		var mismatch *parlia.SystemTxMismatchError
		if errors.As(procErr, &mismatch) {
			rep.Diffs = append(rep.Diffs, systemTxDiffs(c.engine, "", mismatch.Got, mismatch.Expected)...)
		} else {
			rep.Diffs = append(rep.Diffs, Diff{Kind: "process", Where: firstLine(procErr.Error())})
		}
		partial := tracker.receipts
		if len(partial) > len(chainReceipts) {
			partial = partial[:len(chainReceipts)]
		}
		rep.Diffs = append(rep.Diffs, compareReceipts(partial, chainReceipts[:len(partial)])...)
		rep.Info = c.wouldProduce(block, parent, reader, postReader, chainReceipts, hints)
	}
	if err := postReader.Err(); err != nil {
		if len(rep.Diffs) == 0 {
			unchecked(fmt.Errorf("post-state comparison: %w", err))
			return
		}
		rep.Notes = append(rep.Notes, "post-state comparison incomplete: "+firstLine(err.Error()))
	}
	if len(rep.Diffs) > 0 {
		rep.Verdict = VerdictMismatch
	}
	if rec != nil {
		c.LastFixture = c.fixture(rec, rep, header)
	}
}

// uncomparedState decides a block whose state root could not be computed. The
// per-key comparison can stand in for the root only when it covered the keys the
// chain touched, which is what the touch hints supply; without them it covered
// only the keys this build touched, so a block with no difference found has not
// really been checked. Differences already found are proven either way.
func uncomparedState(hintsErr, rootErr error, diffs int) error {
	if hintsErr == nil || diffs > 0 {
		return nil
	}
	return fmt.Errorf("state root not computable (%s) and no touch hints (%s)", firstLine(rootErr.Error()), firstLine(hintsErr.Error()))
}

// dataError is non-nil when the replay read something it could not verify, or
// Parlia made a contract read the replay could not serve. Either makes everything
// executed after it meaningless — including a "clean" Finalize, because the
// Snake8Fix frequency check fails open on a stake-read error.
func (c *Checker) dataError(reader *remoteReader) error {
	if err := reader.Err(); err != nil {
		return fmt.Errorf("parent state: %w", err)
	}
	if err := c.backend.err(); err != nil {
		return fmt.Errorf("parlia contract read: %w", err)
	}
	return nil
}

// wouldProduce is the informational pass after a rejected block: user
// transactions applied as Process does, then every system transaction this build
// generates, compared with the chain. It shows what differs (e.g. the accounts a
// wrong Tokenomics deposit leaves behind) but is never part of the verdict.
func (c *Checker) wouldProduce(block *types.Block, parent *types.Header, reader, postReader *remoteReader, chainReceipts types.Receipts, hints map[common.Address][]common.Hash) []Diff {
	header := block.Header()
	statedb, err := newState(reader)
	if err != nil {
		return []Diff{{Kind: "info", Where: "could not open parent state: " + err.Error()}}
	}
	tracker := newTouchTracker()
	hooks := tracker.hooks()
	hooks.OnTxEnd = nil
	hooked := state.NewHookedState(statedb, hooks)
	systemcontracts.TryUpdateBuildInSystemContract(c.cfg, header.Number, parent.Time, header.Time, hooked, true)
	evm := vm.NewEVM(core.NewEVMBlockContext(header, c.chain, nil), hooked, c.cfg, vm.Config{Tracer: hooks})
	// The pre-execution system calls, in Process's order.
	if beaconRoot := block.BeaconRoot(); beaconRoot != nil {
		core.ProcessBeaconBlockRoot(*beaconRoot, evm)
	}
	if c.cfg.IsPrague(header.Number, header.Time) || c.cfg.IsUBT(header.Number, header.Time) {
		core.ProcessParentBlockHash(header.ParentHash, evm)
	}

	var (
		gp       = core.NewGasPool(header.GasLimit)
		userTxs  []*types.Transaction
		receipts []*types.Receipt
		chainSys []*types.Transaction
		out      []Diff
	)
	for i, tx := range block.Transactions() {
		if sys, _ := c.engine.IsSystemTransaction(tx, header); sys {
			chainSys = append(chainSys, tx)
			continue
		}
		statedb.SetTxContext(tx.Hash(), i)
		receipt, err := core.ApplyTransaction(evm, gp, statedb, header, tx)
		if err != nil {
			return append(out, Diff{Kind: "info", Where: fmt.Sprintf("tx %d %s does not apply: %v", i, tx.Hash(), err)})
		}
		userTxs = append(userTxs, tx)
		receipts = append(receipts, receipt)
	}
	assembly := types.CopyHeader(header)
	assembly.GasUsed = gp.Used() // as Process passes it to Finalize
	produced, allReceipts, err := c.engine.FinalizeUnsigned(c.chain, assembly, statedb, &types.Body{Transactions: userTxs}, receipts)
	if err != nil {
		return append(out, Diff{Kind: "info", Where: "this build's Finalize fails: " + firstLine(err.Error())})
	}
	if err := c.dataError(reader); err != nil {
		return append(out, Diff{Kind: "info", Where: "incomplete: " + firstLine(err.Error())})
	}
	ourSys := produced.Transactions()[len(userTxs):]
	for i := 0; i < max(len(ourSys), len(chainSys)); i++ {
		var chainTx, ourTx *types.Transaction
		if i < len(chainSys) {
			chainTx = chainSys[i]
		}
		if i < len(ourSys) {
			ourTx = ourSys[i]
		}
		// Beyond the leading line, systemTxDiffs lists only the fields that differ.
		if d := systemTxDiffs(c.engine, fmt.Sprintf("system tx %d", i), chainTx, ourTx); chainTx == nil || ourTx == nil || len(d) > 1 {
			out = append(out, d...)
		}
	}
	// Receipts of generated system transactions carry this build's hash for an
	// unsigned transaction, so compare them only on what execution decides.
	for _, d := range compareReceipts(allReceipts, chainReceipts) {
		if d.Kind != "tx.hash" {
			out = append(out, d)
		}
	}
	keys := mergeKeys(reader.Touched(), tracker.touched(), hints)
	include := func(a common.Address) {
		if _, ok := keys[a]; !ok {
			keys[a] = nil
		}
	}
	for _, tx := range ourSys {
		if tx.To() != nil {
			include(*tx.To())
		}
	}
	include(header.Coinbase)
	out = append(out, compareState(statedb, postReader, keys)...)
	return out
}

// fixture assembles what was read into a FullFixture.
func (c *Checker) fixture(rec *recorder, rep *BlockReport, header *types.Header) *FullFixture {
	if rep.Verdict == VerdictUnchecked || c.remoteGenesis == nil {
		return nil
	}
	snap, err := c.engine.ExportSnapshot(header.ParentHash)
	if err != nil {
		return nil
	}
	n := header.Number.Uint64()
	f := &FullFixture{
		Genesis:     c.genesis,
		Number:      n,
		Expect:      rep.Verdict.String(),
		ExpectDiffs: rep.DiffKinds(),
		Snapshot:    snap,
	}
	f.GenesisHeader, _ = rlp.EncodeToBytes(c.remoteGenesis)
	for h := hashWindowStart(n); h <= n; h++ {
		enc, _ := rlp.EncodeToBytes(c.header(h))
		f.Headers = append(f.Headers, enc)
	}
	rec.fill(f)
	return f
}

// ---------------------------------------------------------------------------
// Comparisons
// ---------------------------------------------------------------------------

func compareReceipts(ours, chain []*types.Receipt) []Diff {
	var out []Diff
	if len(ours) != len(chain) {
		out = append(out, Diff{Kind: "tx.count", Chain: fmt.Sprint(len(chain)), Ours: fmt.Sprint(len(ours))})
	}
	for i := 0; i < min(len(ours), len(chain)); i++ {
		o, c := ours[i], chain[i]
		where := fmt.Sprintf("tx %d %s", i, short(c.TxHash))
		if o.TxHash != c.TxHash {
			out = append(out, Diff{Kind: "tx.hash", Where: fmt.Sprintf("tx %d", i), Chain: c.TxHash.Hex(), Ours: o.TxHash.Hex()})
		}
		if o.Status != c.Status {
			out = append(out, Diff{Kind: "tx.status", Where: where, Chain: fmt.Sprint(c.Status), Ours: fmt.Sprint(o.Status)})
		}
		if o.GasUsed != c.GasUsed {
			out = append(out, Diff{Kind: "tx.gasUsed", Where: where, Chain: fmt.Sprint(c.GasUsed), Ours: fmt.Sprint(o.GasUsed)})
		}
		if d, word := compareLogs(o.Logs, c.Logs); d != "" {
			out = append(out, Diff{Kind: "tx.logs", Where: where + ": " + d, word: word})
		}
	}
	return out
}

// compareLogs describes the first difference between two log lists. When it is
// one 32-byte word (a topic, or a word of equally long data), it also returns
// that word on both sides, for the report to show instead of the whole blob.
func compareLogs(ours, chain []*types.Log) (string, *wordDiff) {
	if len(ours) != len(chain) {
		return fmt.Sprintf("chain emitted %d logs, this build %d", len(chain), len(ours)), nil
	}
	for i := range ours {
		o, c := ours[i], chain[i]
		if o.Address != c.Address {
			return fmt.Sprintf("log %d address: chain %s, this build %s", i, c.Address, o.Address), nil
		}
		if len(o.Topics) != len(c.Topics) {
			return fmt.Sprintf("log %d: chain has %d topics, this build %d", i, len(c.Topics), len(o.Topics)), nil
		}
		if string(o.Data) != string(c.Data) {
			return fmt.Sprintf("log %d data: chain %#x, this build %#x", i, c.Data, o.Data), dataWordDiff(i, c.Data, o.Data)
		}
		for j := range o.Topics {
			if o.Topics[j] != c.Topics[j] {
				return fmt.Sprintf("log %d topic %d: chain %s, this build %s", i, j, c.Topics[j], o.Topics[j]),
					&wordDiff{What: fmt.Sprintf("log %d, topic %d", i, j), Chain: c.Topics[j], Ours: o.Topics[j]}
			}
		}
	}
	return "", nil
}

// dataWordDiff finds the first differing 32-byte word of two ABI-encoded data
// blobs, or returns nil when they are not word-aligned data of the same length.
func dataWordDiff(log int, chain, ours []byte) *wordDiff {
	if len(chain) != len(ours) || len(chain)%32 != 0 {
		return nil
	}
	var d *wordDiff
	for k := 0; k < len(chain)/32; k++ {
		c, o := chain[k*32:(k+1)*32], ours[k*32:(k+1)*32]
		if string(c) == string(o) {
			continue
		}
		if d == nil {
			d = &wordDiff{What: fmt.Sprintf("log %d, data word %d", log, k), Chain: common.BytesToHash(c), Ours: common.BytesToHash(o)}
		} else {
			d.More++
		}
	}
	return d
}

// blockTotals is the ValidateState half of core.BlockValidator minus the state
// root, which the caller compares separately so it can report it as uncomputable.
func blockTotals(engine consensus.Engine, header *types.Header, res *core.ProcessResult) []Diff {
	var out []Diff
	if res.GasUsed != header.GasUsed {
		out = append(out, Diff{Kind: "block.gasUsed", Chain: fmt.Sprint(header.GasUsed), Ours: fmt.Sprint(res.GasUsed)})
	}
	receipts := res.Receipts
	for _, r := range receipts {
		r.Bloom = types.CreateBloom(r)
	}
	if bloom := types.MergeBloom(receipts); bloom != header.Bloom {
		out = append(out, Diff{Kind: "block.bloom", Where: "logs bloom differs"})
	}
	if root := types.DeriveSha(receipts, trie.NewStackTrie(nil)); root != header.ReceiptHash {
		out = append(out, Diff{Kind: "block.receiptsRoot", Chain: header.ReceiptHash.Hex(), Ours: root.Hex()})
	}
	if err := engine.VerifyRequests(header, res.Requests); err != nil {
		out = append(out, Diff{Kind: "block.requests", Where: firstLine(err.Error())})
	}
	return out
}

// compareState compares this build's post-state with the chain's, key by key,
// reading the chain's values from proofs against the block's own state root.
func compareState(statedb *state.StateDB, post *remoteReader, keys map[common.Address][]common.Hash) []Diff {
	_ = post.Prefetch(keys)
	var out []Diff
	for _, addr := range sortedKeys(keys) {
		chainAcct, err := post.Account(addr)
		if err != nil {
			return out // latched; the caller reports it
		}
		ours := statedb.Exist(addr)
		where := addr.Hex()
		switch {
		case chainAcct == nil && !ours:
			continue
		case chainAcct == nil || !ours:
			out = append(out, Diff{Kind: "account.exists", Where: where, Chain: fmt.Sprint(chainAcct != nil), Ours: fmt.Sprint(ours)})
			continue
		}
		if b := statedb.GetBalance(addr); b.Cmp(chainAcct.Balance) != 0 {
			out = append(out, Diff{Kind: "account.balance", Where: where, Chain: chainAcct.Balance.String(), Ours: b.String()})
		}
		if nonce := statedb.GetNonce(addr); nonce != chainAcct.Nonce {
			out = append(out, Diff{Kind: "account.nonce", Where: where, Chain: fmt.Sprint(chainAcct.Nonce), Ours: fmt.Sprint(nonce)})
		}
		if ch := statedb.GetCodeHash(addr); ch != common.BytesToHash(chainAcct.CodeHash) {
			out = append(out, Diff{Kind: "account.codeHash", Where: where, Chain: common.BytesToHash(chainAcct.CodeHash).Hex(), Ours: ch.Hex()})
		}
		for _, slot := range keys[addr] {
			chainValue, err := post.Storage(addr, slot)
			if err != nil {
				return out
			}
			if v := statedb.GetState(addr, slot); v != chainValue {
				out = append(out, Diff{Kind: "storage", Where: fmt.Sprintf("%s slot %s", addr.Hex(), slot.Hex()), Chain: chainValue.Hex(), Ours: v.Hex()})
			}
		}
	}
	return out
}

func mergeKeys(sets ...map[common.Address][]common.Hash) map[common.Address][]common.Hash {
	out := make(map[common.Address][]common.Hash)
	for _, set := range sets {
		for addr, slots := range set {
			out[addr] = append(out[addr], slots...)
		}
	}
	for addr, slots := range out {
		out[addr] = dedupHashes(slots)
	}
	return out
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// ---------------------------------------------------------------------------
// Tracing: what this build wrote, and the receipts that survive a rejection
// ---------------------------------------------------------------------------

type touchTracker struct {
	mu       sync.Mutex
	keys     map[common.Address]map[common.Hash]struct{}
	receipts []*types.Receipt
}

func newTouchTracker() *touchTracker {
	return &touchTracker{keys: make(map[common.Address]map[common.Hash]struct{})}
}

func (t *touchTracker) touch(addr common.Address, slot *common.Hash) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.keys[addr] == nil {
		t.keys[addr] = make(map[common.Hash]struct{})
	}
	if slot != nil {
		t.keys[addr][*slot] = struct{}{}
	}
}

func (t *touchTracker) hooks() *tracing.Hooks {
	return &tracing.Hooks{
		OnTxEnd: func(receipt *types.Receipt, err error) {
			if receipt != nil && err == nil {
				t.mu.Lock()
				t.receipts = append(t.receipts, receipt)
				t.mu.Unlock()
			}
		},
		OnBalanceChange: func(addr common.Address, _, _ *big.Int, _ tracing.BalanceChangeReason) { t.touch(addr, nil) },
		OnNonceChangeV2: func(addr common.Address, _, _ uint64, _ tracing.NonceChangeReason) { t.touch(addr, nil) },
		OnCodeChangeV2: func(addr common.Address, _ common.Hash, _ []byte, _ common.Hash, _ []byte, _ tracing.CodeChangeReason) {
			t.touch(addr, nil)
		},
		OnStorageChange: func(addr common.Address, slot common.Hash, _, _ common.Hash) { t.touch(addr, &slot) },
	}
}

func (t *touchTracker) touched() map[common.Address][]common.Hash {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[common.Address][]common.Hash, len(t.keys))
	for addr, slots := range t.keys {
		out[addr] = sortedKeys(slots)
	}
	return out
}

// ---------------------------------------------------------------------------
// The ethapi backend behind Parlia's contract reads
// ---------------------------------------------------------------------------

// replayBackend answers the eth_calls Parlia makes from consensus (Tokenomics
// supply, validator set, stakes) locally, against the block's parent state read
// through the same verified reader. Only the parent is served — an importing node
// at block N has N-1 as its head, so "latest" is the parent too — and any other
// request is recorded as an error, which makes the block "could not check": the
// Snake8Fix frequency check fails open on such an error (parlia.go,
// verifySnake8FrequencyData), so without this it would silently skip.
//
// Everything else in ethapi.Backend is left to the embedded nil interface: a
// consensus path reaching for it is a bug this should surface, not paper over.
type replayBackend struct {
	ethapi.Backend

	cfg    *params.ChainConfig
	engine consensus.Engine
	chain  *core.HeaderChain

	mu     sync.Mutex
	parent *types.Header
	reader *remoteReader
	first  error // the first failed request since reset
	// fail makes every state request fail, for tests of the fail-open guard.
	fail bool
}

func (b *replayBackend) reset(parent *types.Header, reader *remoteReader) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.parent, b.reader, b.first = parent, reader, nil
}

func (b *replayBackend) err() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.first
}

func (b *replayBackend) record(err error) error {
	b.mu.Lock()
	if b.first == nil {
		b.first = err
	}
	b.mu.Unlock()
	return err
}

func (b *replayBackend) ChainConfig() *params.ChainConfig { return b.cfg }
func (b *replayBackend) Engine() consensus.Engine         { return b.engine }
func (b *replayBackend) CurrentHeader() *types.Header {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.parent
}

// RPCGasCap mirrors a default node: consensus eth_calls are capped by it.
func (b *replayBackend) RPCGasCap() uint64 { return ethconfig.Defaults.RPCGasCap }

// RPCEVMTimeout is disabled: a timeout is node-local, and here a slow proof fetch
// inside a call would otherwise masquerade as a consensus outcome.
func (b *replayBackend) RPCEVMTimeout() time.Duration { return 0 }

func (b *replayBackend) HeaderByNumber(_ context.Context, number rpc.BlockNumber) (*types.Header, error) {
	if number < 0 {
		return b.CurrentHeader(), nil
	}
	if h := b.chain.GetHeaderByNumber(uint64(number)); h != nil {
		return h, nil
	}
	return nil, b.record(fmt.Errorf("header %d not loaded", number))
}

func (b *replayBackend) HeaderByHash(_ context.Context, hash common.Hash) (*types.Header, error) {
	if h := b.chain.GetHeaderByHash(hash); h != nil {
		return h, nil
	}
	return nil, b.record(fmt.Errorf("header %s not loaded", hash))
}

func (b *replayBackend) GetEVM(_ context.Context, statedb *state.StateDB, _ *types.Header, vmConfig *vm.Config, blockCtx *vm.BlockContext) *vm.EVM {
	return vm.NewEVM(*blockCtx, statedb, b.cfg, *vmConfig)
}

func (b *replayBackend) StateAndHeaderByNumberOrHash(_ context.Context, blockNrOrHash rpc.BlockNumberOrHash) (*state.StateDB, *types.Header, error) {
	b.mu.Lock()
	parent, reader, fail := b.parent, b.reader, b.fail
	b.mu.Unlock()
	if fail {
		return nil, nil, b.record(errors.New("state unavailable (test)"))
	}
	ok := false
	if hash, isHash := blockNrOrHash.Hash(); isHash {
		ok = hash == parent.Hash()
	} else if number, isNum := blockNrOrHash.Number(); isNum {
		ok = number < 0 || uint64(number) == parent.Number.Uint64()
	}
	if !ok {
		return nil, nil, b.record(fmt.Errorf("state for %s requested; only the parent %d is available", blockNrOrHash.String(), parent.Number))
	}
	statedb, err := newState(reader)
	if err != nil {
		return nil, nil, b.record(err)
	}
	return statedb, parent, nil
}
