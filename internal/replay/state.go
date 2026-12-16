package replay

import (
	"context"
	"fmt"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/triedb"
)

// remoteReader is a state.Reader over one block's state, served lazily from
// eth_getProof answers that are verified against that block's state root before
// any value is handed out. Every verified node also lands in the pool, which is
// what lets StateDB.IntermediateRoot hash the post-state with no local database.
//
// A fetch or verification failure is latched: the StateDB it feeds reads it as a
// missing account or an empty slot and carries on, so the execution after that
// point is meaningless, and the caller must report the block as "could not
// check" whenever Err is non-nil — never as a difference.
type remoteReader struct {
	ctx   context.Context
	src   Source
	pool  ethdb.Database
	codes *lru.Cache[common.Hash, []byte]
	block common.Hash // block whose post-state this reads
	root  common.Hash // that block's state root

	mu       sync.Mutex
	accounts map[common.Address]*types.StateAccount // nil value: proven absent
	slots    map[common.Address]map[common.Hash]common.Hash
	err      error
}

func newRemoteReader(ctx context.Context, src Source, pool ethdb.Database, codes *lru.Cache[common.Hash, []byte], block, root common.Hash) *remoteReader {
	return &remoteReader{
		ctx:      ctx,
		src:      src,
		pool:     pool,
		codes:    codes,
		block:    block,
		root:     root,
		accounts: make(map[common.Address]*types.StateAccount),
		slots:    make(map[common.Address]map[common.Hash]common.Hash),
	}
}

// Err is the first fetch or verification failure, if any.
func (r *remoteReader) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

func (r *remoteReader) latch(err error) error {
	if r.err == nil {
		r.err = err
	}
	return err
}

// Touched lists every account and slot read so far.
func (r *remoteReader) Touched() map[common.Address][]common.Hash {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[common.Address][]common.Hash, len(r.accounts))
	for addr := range r.accounts {
		out[addr] = nil
	}
	for addr, slots := range r.slots {
		out[addr] = append(out[addr], sortedKeys(slots)...)
	}
	return out
}

// Prefetch fetches every listed account and slot not already cached, in batches.
// A failure is returned but not latched: the lazy path will retry anything the
// execution actually reads and latch then.
func (r *remoteReader) Prefetch(keys map[common.Address][]common.Hash) error {
	r.mu.Lock()
	var reqs []ProofRequest
	for _, addr := range sortedKeys(keys) {
		var missing []common.Hash
		for _, slot := range keys[addr] {
			if _, ok := r.slots[addr][slot]; !ok {
				missing = append(missing, slot)
			}
		}
		if _, ok := r.accounts[addr]; ok && len(missing) == 0 {
			continue
		}
		reqs = append(reqs, ProofRequest{Address: addr, Slots: dedupHashes(missing)})
	}
	r.mu.Unlock()
	if len(reqs) == 0 {
		return nil
	}
	return r.fetch(reqs)
}

// fetch asks the source for proofs and verifies each before caching it.
func (r *remoteReader) fetch(reqs []ProofRequest) error {
	proofs, err := r.src.Proofs(r.ctx, r.block, reqs)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		return fmt.Errorf("proofs at %s: %v", r.block, err)
	}
	// A short answer would leave accounts uncached, which Account then reads as
	// "proven absent"; a long one has nothing to be checked against.
	if len(proofs) != len(reqs) {
		return fmt.Errorf("proofs at %s: asked for %d proofs, got %d", r.block, len(reqs), len(proofs))
	}
	for i, p := range proofs {
		if p == nil || p.Address != reqs[i].Address {
			got := "nothing"
			if p != nil {
				got = p.Address.Hex()
			}
			return fmt.Errorf("proof %d answers %s, asked for %s", i, got, reqs[i].Address)
		}
		addNodes(r.pool, asBytes(p.AccountProof))
		acct, err := proveAccount(r.pool, r.root, p.Address)
		if err != nil {
			return err
		}
		r.accounts[p.Address] = acct
		storageRoot := types.EmptyRootHash
		if acct != nil {
			storageRoot = acct.Root
		}
		answered := make(map[common.Hash]bool, len(p.StorageProof))
		for _, sp := range p.StorageProof {
			addNodes(r.pool, asBytes(sp.Proof))
			answered[sp.Key] = true
		}
		for _, slot := range reqs[i].Slots {
			if !answered[slot] && storageRoot != types.EmptyRootHash {
				return fmt.Errorf("proof of %s omits slot %s", p.Address, slot)
			}
			value, err := proveSlot(r.pool, storageRoot, p.Address, slot)
			if err != nil {
				return err
			}
			if r.slots[p.Address] == nil {
				r.slots[p.Address] = make(map[common.Hash]common.Hash)
			}
			r.slots[p.Address][slot] = value
		}
	}
	return nil
}

// Account implements state.Reader.
func (r *remoteReader) Account(addr common.Address) (*types.StateAccount, error) {
	r.mu.Lock()
	acct, ok := r.accounts[addr]
	r.mu.Unlock()
	if !ok {
		if err := r.fetch([]ProofRequest{{Address: addr}}); err != nil {
			r.mu.Lock()
			defer r.mu.Unlock()
			return nil, r.latch(err)
		}
		r.mu.Lock()
		acct = r.accounts[addr]
		r.mu.Unlock()
	}
	if acct == nil {
		return nil, nil
	}
	cpy := *acct
	return &cpy, nil
}

// Storage implements state.Reader.
func (r *remoteReader) Storage(addr common.Address, slot common.Hash) (common.Hash, error) {
	r.mu.Lock()
	value, ok := r.slots[addr][slot]
	r.mu.Unlock()
	if ok {
		return value, nil
	}
	if err := r.fetch([]ProofRequest{{Address: addr, Slots: []common.Hash{slot}}}); err != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		return common.Hash{}, r.latch(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.slots[addr][slot], nil
}

// Code implements state.Reader. Code is content-addressed, so the cache is shared
// across blocks and workers. The interface has no error return: a fetch or
// verification failure is latched and surfaces through Err (dataError), which
// turns the verdict into "unchecked".
func (r *remoteReader) Code(addr common.Address, codeHash common.Hash) []byte {
	code, _ := r.code(addr, codeHash)
	return code
}

func (r *remoteReader) code(addr common.Address, codeHash common.Hash) ([]byte, error) {
	if codeHash == types.EmptyCodeHash || codeHash == (common.Hash{}) {
		return nil, nil
	}
	if code, ok := r.codes.Get(codeHash); ok {
		// Served from the shared cache, so the source never saw it; a recording
		// source still needs it in the fixture.
		if rec, ok := r.src.(*recorder); ok {
			rec.noteCode(code)
		}
		return code, nil
	}
	code, err := r.src.Code(r.ctx, r.block, addr, codeHash)
	if err == nil {
		err = verifyCode(code, codeHash, addr)
	} else {
		err = fmt.Errorf("code of %s: %v", addr, err)
	}
	if err != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		return nil, r.latch(err)
	}
	r.codes.Add(codeHash, code)
	rawdb.WriteCode(r.pool, codeHash, code)
	return code, nil
}

// CodeSize implements state.Reader.
func (r *remoteReader) CodeSize(addr common.Address, codeHash common.Hash) int {
	return len(r.Code(addr, codeHash))
}

// Has implements state.Reader.
func (r *remoteReader) Has(addr common.Address, codeHash common.Hash) bool {
	return len(r.Code(addr, codeHash)) > 0
}

// newState opens a StateDB at root that reads through r and hashes through the pool.
func newState(r *remoteReader) (*state.StateDB, error) {
	db := state.NewDatabase(triedb.NewDatabase(r.pool, triedb.HashDefaults), nil)
	return state.NewWithReader(r.root, db, r)
}
