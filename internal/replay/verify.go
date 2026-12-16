package replay

// Everything a Source returns is checked here against a hash this build computes,
// before it is used. The anchor is the source's header chain: the block must hash
// to the header at its height, every header below it must hash to its child's
// parentHash, and every proof, code blob and receipt list must hash up to a root
// in one of those headers. A Source that lies about anything under that chain
// therefore produces an error — which the replay reports as "could not check" —
// and never a wrong value.
//
// The header chain itself is trusted: only block 0 is compared with this build's
// genesis, and nothing checks the headers above it against a checkpoint or back
// to genesis. A source serving a coherent non-canonical chain gets a verdict about
// that chain.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
)

// verifyLinked checks that headers are consecutive and each one's parentHash is
// the hash of the one before, recomputing every hash.
func verifyLinked(headers []*types.Header) error {
	for i := 1; i < len(headers); i++ {
		prev, cur := headers[i-1], headers[i]
		if cur.Number.Uint64() != prev.Number.Uint64()+1 {
			return fmt.Errorf("header %d follows %d", cur.Number, prev.Number)
		}
		if cur.ParentHash != prev.Hash() {
			return fmt.Errorf("header %d does not link to header %d: parentHash %s, parent hashes to %s",
				cur.Number, prev.Number, cur.ParentHash, prev.Hash())
		}
	}
	return nil
}

// decodeBlock decodes a raw block and checks it is the block of the given header.
func decodeBlock(raw []byte, header *types.Header) (*types.Block, error) {
	block := new(types.Block)
	if err := rlp.DecodeBytes(raw, block); err != nil {
		return nil, fmt.Errorf("decode raw block: %v", err)
	}
	if block.Hash() != header.Hash() {
		return nil, fmt.Errorf("raw block hashes to %s, header %d to %s", block.Hash(), header.Number, header.Hash())
	}
	return block, nil
}

// verifyBody reimplements the data-integrity half of ValidateBody, which
// needs a *core.BlockChain: the block's hash only covers its header, so the body
// has to be checked against the roots in it. A failure means the source served a
// body that is not this block's, which says nothing about this build.
func verifyBody(block *types.Block) error {
	header := block.Header()
	if hash := types.CalcUncleHash(block.Uncles()); hash != header.UncleHash {
		return fmt.Errorf("uncle root %s, header says %s", hash, header.UncleHash)
	}
	if hash := types.DeriveSha(block.Transactions(), trie.NewStackTrie(nil)); hash != header.TxHash {
		return fmt.Errorf("transaction root %s, header says %s", hash, header.TxHash)
	}
	// As core.BlockValidator: after Shanghai the header commits to a (for Parlia,
	// always empty) withdrawals list, before it there must be none.
	if header.WithdrawalsHash != nil {
		if block.Withdrawals() == nil {
			return fmt.Errorf("header commits to withdrawals, body has none")
		}
		if hash := types.DeriveSha(block.Withdrawals(), trie.NewStackTrie(nil)); hash != *header.WithdrawalsHash {
			return fmt.Errorf("withdrawals root %s, header says %s", hash, *header.WithdrawalsHash)
		}
	} else if block.Withdrawals() != nil {
		return fmt.Errorf("body carries withdrawals before Shanghai")
	}
	return nil
}

// decodeReceipts parses an eth_getBlockReceipts answer and checks it hashes to the
// block's receipt root, so it can stand as "what the chain produced".
//
// The root covers only the consensus fields — status, cumulative gas, bloom and
// logs — so everything else in the JSON is the endpoint's word. The two other
// fields the comparison reads are therefore replaced with values derived from
// verified data: TxHash from the block's (body-verified) transactions, GasUsed
// from consecutive cumulative gas. The block must already have passed verifyBody.
func decodeReceipts(raw json.RawMessage, block *types.Block) (types.Receipts, error) {
	var receipts types.Receipts
	if err := json.Unmarshal(raw, &receipts); err != nil {
		return nil, fmt.Errorf("decode receipts: %v", err)
	}
	if hash := types.DeriveSha(receipts, trie.NewStackTrie(nil)); hash != block.ReceiptHash() {
		return nil, fmt.Errorf("chain receipts hash to %s, header says %s", hash, block.ReceiptHash())
	}
	txs := block.Transactions()
	if len(receipts) != len(txs) {
		return nil, fmt.Errorf("chain has %d receipts for %d transactions", len(receipts), len(txs))
	}
	var prev uint64
	for i, r := range receipts {
		if r.CumulativeGasUsed < prev {
			return nil, fmt.Errorf("receipt %d cumulative gas %d is below the previous %d", i, r.CumulativeGasUsed, prev)
		}
		r.TxHash = txs[i].Hash()
		r.GasUsed = r.CumulativeGasUsed - prev
		prev = r.CumulativeGasUsed
	}
	return receipts, nil
}

// addNodes puts proof nodes into a pool keyed by their own hash. That is safe to
// do before verification, and to share across proofs: a node can only ever be
// found under the hash of its content, so a tampered node lands under a hash
// nothing references and a proof that needs the genuine one still fails.
func addNodes(pool ethdb.KeyValueWriter, nodes [][]byte) {
	for _, n := range nodes {
		rawdb.WriteLegacyTrieNode(pool, crypto.Keccak256Hash(n), n)
	}
}

func asBytes(nodes []hexutil.Bytes) [][]byte {
	out := make([][]byte, len(nodes))
	for i, n := range nodes {
		out[i] = n
	}
	return out
}

// proveAccount walks the account trie from root to addr through the pool and
// decodes the leaf. A nil account means the proof shows addr does not exist.
func proveAccount(pool ethdb.KeyValueReader, root common.Hash, addr common.Address) (*types.StateAccount, error) {
	value, err := trie.VerifyProof(root, crypto.Keccak256(addr.Bytes()), pool)
	if err != nil {
		return nil, fmt.Errorf("account %s against state root %s: %v", addr, root, err)
	}
	if value == nil {
		return nil, nil
	}
	acct := new(types.StateAccount)
	if err := rlp.DecodeBytes(value, acct); err != nil {
		return nil, fmt.Errorf("account %s: bad leaf: %v", addr, err)
	}
	return acct, nil
}

// proveSlot walks a storage trie from root to slot through the pool.
func proveSlot(pool ethdb.KeyValueReader, root common.Hash, addr common.Address, slot common.Hash) (common.Hash, error) {
	if root == types.EmptyRootHash || root == (common.Hash{}) {
		return common.Hash{}, nil
	}
	value, err := trie.VerifyProof(root, crypto.Keccak256(slot.Bytes()), pool)
	if err != nil {
		return common.Hash{}, fmt.Errorf("%s slot %s against storage root %s: %v", addr, slot, root, err)
	}
	if value == nil {
		return common.Hash{}, nil
	}
	_, content, _, err := rlp.Split(value)
	if err != nil {
		return common.Hash{}, fmt.Errorf("%s slot %s: bad leaf: %v", addr, slot, err)
	}
	return common.BytesToHash(content), nil
}

// verifyCode checks code against the code hash a proven account carries.
func verifyCode(code []byte, codeHash common.Hash, addr common.Address) error {
	if got := hashOf(code); got != codeHash {
		return fmt.Errorf("code of %s hashes to %s, account says %s", addr, got, codeHash)
	}
	return nil
}

func hashOf(b []byte) common.Hash { return crypto.Keccak256Hash(b) }

// sortedKeys returns a map's keys in byte order, for deterministic output.
func sortedKeys[K interface {
	comparable
	Cmp(K) int
}, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b K) int { return a.Cmp(b) })
	return keys
}

func dedupHashes(in []common.Hash) []common.Hash {
	slices.SortFunc(in, func(a, b common.Hash) int { return bytes.Compare(a[:], b[:]) })
	return slices.Compact(in)
}
