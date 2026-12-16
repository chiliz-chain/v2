package replay

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb/database"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
)

func memDB() ethdb.Database { return rawdb.NewMemoryDatabase() }

// localState is a small committed state that can produce EIP-1186 proofs with
// trie.Prove, standing in for an eth_getProof endpoint.
type localState struct {
	root            common.Hash
	db              database.NodeDatabase
	alice, contract common.Address
	slot, value     common.Hash
	code            []byte
	codes           map[common.Hash][]byte
}

func newLocalState(t *testing.T) *localState {
	t.Helper()
	fx := &localState{
		alice:    common.HexToAddress("0xa11ce"),
		contract: common.HexToAddress("0xc0de"),
		slot:     common.HexToHash("0x01"),
		value:    common.HexToHash("0x2a"),
		code:     []byte{0x60, 0x00, 0x60, 0x00, 0xf3},
		codes:    map[common.Hash][]byte{},
	}
	statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)
	statedb.SetNonce(fx.alice, 7, tracing.NonceChangeUnspecified)
	statedb.SetBalance(fx.alice, uint256.NewInt(1000), tracing.BalanceChangeUnspecified)
	statedb.SetCode(fx.contract, fx.code, tracing.CodeChangeUnspecified)
	statedb.SetState(fx.contract, fx.slot, fx.value)
	statedb.SetState(fx.contract, common.HexToHash("0x02"), common.HexToHash("0x03"))
	// Enough filler that proofs are longer than a single root node.
	for i := 0; i < 64; i++ {
		statedb.SetBalance(common.BytesToAddress(crypto.Keccak256([]byte{byte(i)})), uint256.NewInt(uint64(i+1)), tracing.BalanceChangeUnspecified)
	}
	fx.root, err = statedb.Commit(0, true, false)
	require.NoError(t, err)
	fx.db = statedb.Database().TrieDB()
	fx.codes[crypto.Keccak256Hash(fx.code)] = fx.code
	return fx
}

type nodeList []hexutil.Bytes

func (l *nodeList) Put(_ []byte, value []byte) error {
	*l = append(*l, common.CopyBytes(value))
	return nil
}
func (l *nodeList) Delete([]byte) error { panic("not supported") }

func (fx *localState) prove(t *testing.T, addr common.Address, slots []common.Hash) *AccountProof {
	t.Helper()
	tr, err := trie.NewStateTrie(trie.StateTrieID(fx.root), fx.db)
	require.NoError(t, err)
	var accountProof nodeList
	require.NoError(t, tr.Prove(crypto.Keccak256(addr.Bytes()), &accountProof))
	p := &AccountProof{Address: addr, AccountProof: accountProof}

	acct := new(types.StateAccount)
	if blob, err := tr.GetAccount(addr); err == nil && blob != nil {
		acct = blob
	}
	for _, slot := range slots {
		var storageProof nodeList
		if acct.Root != (common.Hash{}) && acct.Root != types.EmptyRootHash {
			st, err := trie.NewStateTrie(trie.StorageTrieID(fx.root, crypto.Keccak256Hash(addr.Bytes()), acct.Root), fx.db)
			require.NoError(t, err)
			require.NoError(t, st.Prove(crypto.Keccak256(slot.Bytes()), &storageProof))
		}
		p.StorageProof = append(p.StorageProof, StorageProof{Key: slot, Proof: storageProof})
	}
	return p
}
