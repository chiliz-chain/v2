package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/stretchr/testify/require"
)

const (
	fixtureGood       = "testdata/full/spicy_14670000.json.gz" // just before the COR-257 window
	fixtureYear1Start = "testdata/full/spicy_25167796.json.gz" // first block of Dragon8Fix year 1
)

func checkFixture(t *testing.T, f *FullFixture, tweak func(*Checker)) *BlockReport {
	t.Helper()
	return checkFixtureWithConfig(t, f, nil, tweak)
}

// checkFixtureWithConfig is checkFixture under cfg in place of the fixture's
// embedded fork schedule (nil keeps it).
func checkFixtureWithConfig(t *testing.T, f *FullFixture, cfg *params.ChainConfig, tweak func(*Checker)) *BlockReport {
	t.Helper()
	src, err := NewFixtureSource(f)
	require.NoError(t, err)
	return checkSource(t, f, src, cfg, tweak)
}

// checkSource is checkFixtureWithConfig over a caller-supplied source for f.
func checkSource(t *testing.T, f *FullFixture, src Source, cfg *params.ChainConfig, tweak func(*Checker)) *BlockReport {
	t.Helper()
	checker, err := NewChecker(context.Background(), src, f.Genesis, cfg, nil)
	require.NoError(t, err)
	require.NoError(t, checker.Preflight(0))
	if tweak != nil {
		tweak(checker)
	}
	return checker.CheckBlock(f.Number)
}

func loadFixture(t *testing.T, path string) *FullFixture {
	t.Helper()
	f, err := LoadFullFixture(path)
	require.NoError(t, err)
	return f
}

func formatted(rep *BlockReport) string {
	var buf bytes.Buffer
	rep.Format(&buf, false)
	return buf.String()
}

// TestFullBlockFixtures replays every committed whole-block fixture offline and
// requires the verdict, and the kinds of difference found, that the fixture pins.
// A fixture flips from mismatch to match only in the PR that fixes the block: if
// this fails elsewhere, a change moved what this build does on a block already on
// chain.
//
// To add a block: replaycheck --full --block N --save-fixture internal/replay/testdata/full,
// then fill in the fixture's comment.
func TestFullBlockFixtures(t *testing.T) {
	paths, err := filepath.Glob("testdata/full/*.json.gz")
	require.NoError(t, err)
	require.NotEmpty(t, paths)
	for _, path := range paths {
		t.Run(strings.TrimSuffix(filepath.Base(path), ".json.gz"), func(t *testing.T) {
			f := loadFixture(t, path)
			rep := checkFixture(t, f, nil)
			out := formatted(rep)
			require.Equal(t, f.Expect, rep.Verdict.String(), "%s\n%s", f.Comment, out)
			require.ElementsMatch(t, f.ExpectDiffs, rep.DiffKinds(), "%s\n%s", f.Comment, out)
		})
	}
}

// TestMovedDragon8FixEpochIsDecoded pins what the report says when the Tokenomics
// deposit differs, on a mismatch that does not depend on the CPU (COR-257, COR-317):
// with the epoch moved, spicy 25,167,796 stays on year 0 of the Dragon8Fix table
// while the chain moved to year 1. Both sides are integer table rows, and the
// chain-side values are golden literals from the block's deposit calldata.
func TestMovedDragon8FixEpochIsDecoded(t *testing.T) {
	f := loadFixture(t, fixtureYear1Start)
	rep := checkFixtureWithConfig(t, f, MovedDragon8FixEpochConfig(), nil)
	require.Equal(t, VerdictMismatch, rep.Verdict, formatted(rep))

	chainSide, ours := map[string]string{}, map[string]string{}
	for _, d := range rep.Diffs {
		chainSide[d.Kind], ours[d.Kind] = d.Chain, d.Ours
	}
	require.Equal(t, "66278081527102500000", chainSide["systx.value"])
	require.Equal(t, "9670766153000000000000000000", chainSide["systx.deposit.newTotalSupply"])
	require.Equal(t, "72043432957447300", chainSide["systx.deposit.inflationPct"])
	require.Equal(t, "87961192355797800", ours["systx.deposit.inflationPct"])
	require.NotContains(t, chainSide, "systx.deposit.validatorAddress", "same validator on both sides")

	// The informational pass (wouldProduce) runs after the rejection and is
	// reported. Offline it cannot finish: the fixture holds proofs only for the
	// slots the chain's own block touched, and this build's wrong deposit reads
	// others, so the pass must say it is incomplete rather than claim a state diff.
	require.Len(t, rep.Info, 1, formatted(rep))
	require.Equal(t, "info", rep.Info[0].Kind, formatted(rep))
	require.True(t, strings.HasPrefix(rep.Info[0].Where, "incomplete: parent state: proofs at "), formatted(rep))
	require.Contains(t, rep.Info[0].Where, "fixture has no proof of", formatted(rep))

	// The shared embedded config is untouched: the real schedule still matches.
	rep = checkFixture(t, f, nil)
	require.Equal(t, VerdictMatch, rep.Verdict, formatted(rep))
}

// The tamper tests change one thing an endpoint could lie about and require the
// block to come out "could not check" — never "match", and never a mismatch that
// would blame this build for bad data.

func requireUnchecked(t *testing.T, rep *BlockReport, reason string) {
	t.Helper()
	require.Equal(t, VerdictUnchecked, rep.Verdict, formatted(rep))
	require.Contains(t, rep.Reason, reason, formatted(rep))
}

func parentOf(t *testing.T, f *FullFixture) *types.Header {
	t.Helper()
	h := new(types.Header)
	require.NoError(t, rlp.DecodeBytes(f.Headers[len(f.Headers)-2], h))
	return h
}

func blockHeader(t *testing.T, f *FullFixture) *types.Header {
	t.Helper()
	h := new(types.Header)
	require.NoError(t, rlp.DecodeBytes(f.Headers[len(f.Headers)-1], h))
	return h
}

func TestFullTamperedProofNode(t *testing.T) {
	f := loadFixture(t, fixtureGood)
	parent, coinbase := parentOf(t, f).Hash(), blockHeader(t, f).Coinbase

	// Corrupt the leaf of the coinbase's account proof at the parent — the block
	// always reads it. Every copy is corrupted: the pool is content-addressed, so a
	// genuine copy anywhere in the fixture would (correctly) still verify.
	var leaf []byte
	for _, g := range f.Proofs {
		for _, a := range g.Accounts {
			if g.Block == parent && a.Address == coinbase {
				leaf = common.CopyBytes(a.AccountProof[len(a.AccountProof)-1])
			}
		}
	}
	require.NotNil(t, leaf, "fixture has no proof of the coinbase at the parent")
	flips := 0
	for _, g := range f.Proofs {
		for _, a := range g.Accounts {
			for _, node := range a.AccountProof {
				if bytes.Equal(node, leaf) {
					node[len(node)-1] ^= 0x01
					flips++
				}
			}
		}
	}
	require.NotZero(t, flips)
	requireUnchecked(t, checkFixture(t, f, nil), "parent state")
}

func TestFullTamperedHeader(t *testing.T) {
	f := loadFixture(t, fixtureGood)
	i := len(f.Headers) - 10
	h := new(types.Header)
	require.NoError(t, rlp.DecodeBytes(f.Headers[i], h))
	h.GasUsed++
	enc, err := rlp.EncodeToBytes(h)
	require.NoError(t, err)
	f.Headers[i] = enc
	requireUnchecked(t, checkFixture(t, f, nil), "does not link")
}

func TestFullTamperedReceipt(t *testing.T) {
	f := loadFixture(t, fixtureGood)
	var receipts []map[string]interface{}
	require.NoError(t, json.Unmarshal(f.Receipts, &receipts))
	require.NotEmpty(t, receipts)
	receipts[0]["status"] = "0x0"
	raw, err := json.Marshal(receipts)
	require.NoError(t, err)
	f.Receipts = raw
	requireUnchecked(t, checkFixture(t, f, nil), "chain receipts hash to")
}

// TestFullReceiptFieldsOutsideTheRoot pins that the receipt fields the receipt
// root does not cover cannot make a correct build look wrong: an endpoint that
// lies about per-transaction gasUsed (with the right cumulative gas) or about
// transactionHash still leaves the block a match.
func TestFullReceiptFieldsOutsideTheRoot(t *testing.T) {
	f := loadFixture(t, fixtureGood)
	var receipts []map[string]interface{}
	require.NoError(t, json.Unmarshal(f.Receipts, &receipts))
	require.NotEmpty(t, receipts)
	for _, r := range receipts {
		r["gasUsed"] = "0x1"
		r["transactionHash"] = common.Hash{0xba, 0xd}.Hex()
	}
	raw, err := json.Marshal(receipts)
	require.NoError(t, err)
	f.Receipts = raw
	rep := checkFixture(t, f, nil)
	require.Equal(t, VerdictMatch, rep.Verdict, formatted(rep))
}

// noHints is a fixture source whose touch-hint trace fails.
type noHints struct{ *FixtureSource }

func (noHints) TouchHints(context.Context, uint64) (map[common.Address][]common.Hash, error) {
	return nil, errors.New("debug_traceBlockByNumber not served")
}

// TestFullNoHintsKeepsRootCheck pins the note-only path: without touch hints the
// state root still decides, so the block keeps a definite verdict.
func TestFullNoHintsKeepsRootCheck(t *testing.T) {
	f := loadFixture(t, fixtureGood)
	fs, err := NewFixtureSource(f)
	require.NoError(t, err)
	rep := checkSource(t, f, noHints{fs}, nil, nil)
	require.Equal(t, VerdictMatch, rep.Verdict, formatted(rep))
	require.Contains(t, strings.Join(rep.Notes, "\n"), "no touch hints")
}

// TestUncomparedState pins that a block is never passed on the per-key
// comparison alone when that comparison could not cover the chain's keys: no
// state root and no touch hints means "could not check", unless a difference was
// already found.
func TestUncomparedState(t *testing.T) {
	rootErr, hintsErr := errors.New("missing trie node"), errors.New("no tracer")
	require.NoError(t, uncomparedState(nil, rootErr, 0), "hints present: the per-key comparison decides")
	require.NoError(t, uncomparedState(hintsErr, rootErr, 1), "a difference found is proven regardless")
	err := uncomparedState(hintsErr, rootErr, 0)
	require.ErrorContains(t, err, "missing trie node")
	require.ErrorContains(t, err, "no tracer")
}

func TestFullDroppedAccount(t *testing.T) {
	f := loadFixture(t, fixtureGood)
	parent, coinbase := parentOf(t, f).Hash(), blockHeader(t, f).Coinbase
	dropped := false
	for gi, g := range f.Proofs {
		if g.Block != parent {
			continue
		}
		kept := g.Accounts[:0]
		for _, a := range g.Accounts {
			if a.Address == coinbase {
				dropped = true
				continue
			}
			kept = append(kept, a)
		}
		f.Proofs[gi].Accounts = kept
	}
	require.True(t, dropped)
	requireUnchecked(t, checkFixture(t, f, nil), "no proof of "+coinbase.Hex())
}

// TestFullContractReadFailureIsUnchecked is the Snake8Fix fail-open guard: Parlia
// swallows a stake-read error and skips its frequency check, and turns other read
// errors into a Finalize failure. Neither may reach the report as a verdict. Here
// every contract read Parlia makes fails; the block must be "could not check".
func TestFullContractReadFailureIsUnchecked(t *testing.T) {
	f := loadFixture(t, fixtureGood)
	rep := checkFixture(t, f, func(c *Checker) { c.backend.fail = true })
	requireUnchecked(t, rep, "parlia contract read")
}

func TestFullPreflightRejectsForeignGenesis(t *testing.T) {
	f := loadFixture(t, fixtureGood)
	g := new(types.Header)
	require.NoError(t, rlp.DecodeBytes(f.GenesisHeader, g))
	g.Extra = append(common.CopyBytes(g.Extra), 0x00)
	f.GenesisHeader, _ = rlp.EncodeToBytes(g)
	src, err := NewFixtureSource(f)
	require.NoError(t, err)
	checker, err := NewChecker(context.Background(), src, f.Genesis, nil, nil)
	require.NoError(t, err)
	require.ErrorContains(t, checker.Preflight(0), "genesis")
}

// ---------------------------------------------------------------------------
// remoteReader against a local trie
// ---------------------------------------------------------------------------

// proofSource answers Proofs from a local state via trie.Prove, optionally
// corrupting the answer.
type proofSource struct {
	Source
	t      *testing.T
	fx     *localState
	mangle func(p *AccountProof)
}

func (s *proofSource) Proofs(_ context.Context, _ common.Hash, reqs []ProofRequest) ([]*AccountProof, error) {
	var out []*AccountProof
	for _, req := range reqs {
		p := s.fx.prove(s.t, req.Address, req.Slots)
		if s.mangle != nil {
			s.mangle(p)
		}
		out = append(out, p)
	}
	return out, nil
}

func (s *proofSource) Code(_ context.Context, _ common.Hash, _ common.Address, codeHash common.Hash) ([]byte, error) {
	return s.fx.codes[codeHash], nil
}

func TestRemoteReader(t *testing.T) {
	fx := newLocalState(t)
	alice, contract, nobody := fx.alice, fx.contract, common.HexToAddress("0xdead")

	read := func(mangle func(*AccountProof)) *remoteReader {
		src := &proofSource{t: t, fx: fx, mangle: mangle}
		return newRemoteReader(context.Background(), src, memDB(), NewCodeCache(), common.Hash{}, fx.root)
	}

	t.Run("good", func(t *testing.T) {
		r := read(nil)
		acct, err := r.Account(alice)
		require.NoError(t, err)
		require.Equal(t, uint64(7), acct.Nonce)
		require.Equal(t, "1000", acct.Balance.String())

		missing, err := r.Account(nobody)
		require.NoError(t, err)
		require.Nil(t, missing)

		v, err := r.Storage(contract, fx.slot)
		require.NoError(t, err)
		require.Equal(t, fx.value, v)
		zero, err := r.Storage(contract, common.HexToHash("0x99"))
		require.NoError(t, err)
		require.Equal(t, common.Hash{}, zero)

		acct, err = r.Account(contract)
		require.NoError(t, err)
		code := r.Code(contract, common.BytesToHash(acct.CodeHash))
		require.Equal(t, fx.code, code)
		require.NoError(t, r.Err())
	})

	t.Run("tampered account leaf", func(t *testing.T) {
		r := read(func(p *AccountProof) {
			leaf := common.CopyBytes(p.AccountProof[len(p.AccountProof)-1])
			leaf[len(leaf)-1] ^= 1
			p.AccountProof[len(p.AccountProof)-1] = leaf
		})
		_, err := r.Account(alice)
		require.Error(t, err)
		require.Error(t, r.Err(), "a verification failure must latch")
	})

	t.Run("tampered storage leaf", func(t *testing.T) {
		r := read(func(p *AccountProof) {
			for i := range p.StorageProof {
				sp := p.StorageProof[i].Proof
				leaf := common.CopyBytes(sp[len(sp)-1])
				leaf[len(leaf)-1] ^= 1
				sp[len(sp)-1] = leaf
			}
		})
		_, err := r.Storage(contract, fx.slot)
		require.Error(t, err)
		require.Error(t, r.Err())
	})

	t.Run("missing node", func(t *testing.T) {
		r := read(func(p *AccountProof) { p.AccountProof = p.AccountProof[:len(p.AccountProof)-1] })
		_, err := r.Account(alice)
		require.ErrorContains(t, err, "missing")
		require.Error(t, r.Err())
	})

	t.Run("wrong code", func(t *testing.T) {
		src := &proofSource{t: t, fx: fx}
		r := newRemoteReader(context.Background(), src, memDB(), NewCodeCache(), common.Hash{}, fx.root)
		require.Nil(t, r.Code(contract, crypto.Keccak256Hash([]byte("something else"))))
		require.Error(t, r.Err(), "a code verification failure must latch")
	})
}

// TestRemoteReaderProofCount pins that an answer with the wrong number of proofs
// latches an error rather than panicking (too many) or leaving an account
// uncached, which Account would read as proven absent (too few).
func TestRemoteReaderProofCount(t *testing.T) {
	fx := newLocalState(t)
	for name, reshape := range map[string]func([]*AccountProof) []*AccountProof{
		"short": func(ps []*AccountProof) []*AccountProof { return ps[:len(ps)-1] },
		"long":  func(ps []*AccountProof) []*AccountProof { return append(ps, ps[0]) },
	} {
		t.Run(name, func(t *testing.T) {
			src := &reshapeSource{proofSource: proofSource{t: t, fx: fx}, reshape: reshape}
			r := newRemoteReader(context.Background(), src, memDB(), NewCodeCache(), common.Hash{}, fx.root)
			_, err := r.Account(fx.alice)
			require.ErrorContains(t, err, "asked for 1 proofs")
			require.Error(t, r.Err(), "a short or long answer must latch")
		})
	}
}

type reshapeSource struct {
	proofSource
	reshape func([]*AccountProof) []*AccountProof
}

func (s *reshapeSource) Proofs(ctx context.Context, block common.Hash, reqs []ProofRequest) ([]*AccountProof, error) {
	out, err := s.proofSource.Proofs(ctx, block, reqs)
	return s.reshape(out), err
}

func TestDecodeStorageKey(t *testing.T) {
	for _, key := range []string{"", "0", "zz", "0xzz"} {
		_, err := decodeStorageKey(key)
		require.Error(t, err, "%q", key)
	}
	b, err := decodeStorageKey("0x5")
	require.NoError(t, err)
	require.Equal(t, []byte{0x05}, b)
	b, err = decodeStorageKey("0x0105")
	require.NoError(t, err)
	require.Equal(t, []byte{0x01, 0x05}, b)
}

// sanity: the fixture proofs really are EIP-1186 node lists, as the RPC decoder
// expects, so a hexutil round trip is lossless.
func TestAccountProofJSON(t *testing.T) {
	p := &AccountProof{Address: common.HexToAddress("0x01"), AccountProof: []hexutil.Bytes{{0x01, 0x02}},
		StorageProof: []StorageProof{{Key: common.HexToHash("0x05"), Proof: []hexutil.Bytes{{0x03}}}}}
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	var back AccountProof
	require.NoError(t, json.Unmarshal(raw, &back))
	require.Equal(t, p, &back)
}

// TestPruneHeadersBoundsTheWindow pins that a long sweep does not keep every
// header it walks: after a check of block n, only the BLOCKHASH window below n
// and one epoch below the cached snapshot stay loaded (plus genesis).
func TestPruneHeadersBoundsTheWindow(t *testing.T) {
	c, err := NewChecker(context.Background(), nil, "spicy", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	epoch := c.cfg.Parlia.Epoch
	const n = 1_000_000
	for num := uint64(1); num <= n; num += 7 {
		c.loaded[num] = common.Hash{1}
	}
	c.loaded[n] = common.Hash{1}
	c.warm, c.warmOK = n-100, true
	c.pruneHeaders(n)

	floor := uint64(n-blockHashWindow) - epoch
	for num := range c.loaded {
		if num != 0 && num < floor {
			t.Fatalf("header %d kept, below the floor %d", num, floor)
		}
	}
	if _, ok := c.loaded[0]; !ok {
		t.Fatal("genesis was pruned")
	}
	if _, ok := c.loaded[n]; !ok {
		t.Fatal("the checked block's header was pruned")
	}
	if _, ok := c.loaded[floor+(7-(floor-1)%7)%7]; !ok {
		t.Fatal("a header at the floor was pruned")
	}

	// A snapshot further back than the BLOCKHASH window lowers the floor.
	for num := uint64(1); num <= n; num++ {
		c.loaded[num] = common.Hash{1}
	}
	c.warm = n - blockHashWindow - 1000
	c.pruneHeaders(n)
	if _, ok := c.loaded[c.warm-epoch]; !ok {
		t.Fatal("pruned a header the snapshot walk can still reach")
	}
	if _, ok := c.loaded[c.warm-epoch-1]; ok {
		t.Fatal("kept a header below the snapshot's floor")
	}
}
