package parlia

import (
	"bytes"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
)

// TestSystemTxMismatchErrorString pins the text of the system-transaction mismatch
// error, which operators grep for in BAD BLOCK reports. Making the error typed
// (COR-313) must not have changed a byte of it; the golden literal below is the
// string the pre-COR-313 fmt.Errorf produced for these inputs.
func TestSystemTxMismatchErrorString(t *testing.T) {
	to := common.HexToAddress("0x0000000000000000000000000000000000007006")
	expected := types.NewTransaction(7, to, big.NewInt(1000), 1<<62, big.NewInt(0), []byte{0xde, 0xad})
	got := types.NewTransaction(7, to, big.NewInt(999), 1<<62, big.NewInt(0), []byte{0xbe, 0xef})
	signer := types.NewEIP155Signer(big.NewInt(88882))

	err := &SystemTxMismatchError{Expected: expected, ExpectedHash: signer.Hash(expected), Got: got}
	const want = "expected tx hash 0x178e33b1b8a761babeb165fbbf0f45aed634cc417acdd55c3b1b775bc54993f5, nonce 7, to 0x0000000000000000000000000000000000007006, value 1000, gas 4611686018427387904, gasPrice 0, data dead\n" +
		"got tx hash 0xf3d80cc56d632b3cb89387f2a6f4cec8b1c6aa293330a0668129f01f6d4e1750, nonce 7, to 0x0000000000000000000000000000000000007006, value 999, gas 4611686018427387904, gasPrice 0, data beef"
	if err.Error() != want {
		t.Fatalf("mismatch error text changed:\n got: %q\nwant: %q", err.Error(), want)
	}
}

// TestApplyTransactionReturnsTypedMismatch pins that an importing-mode system
// transaction mismatch comes out of applyTransaction as a *SystemTxMismatchError
// carrying both transactions, which replaycheck --full decodes side by side. The
// comparison happens before any execution, so a bare engine with only a signer is
// enough (TestParlia_applyTransactionModes covers the same path but is COR-39
// skipped).
func TestApplyTransactionReturnsTypedMismatch(t *testing.T) {
	signer := types.NewEIP155Signer(big.NewInt(88882))
	p := &Parlia{signer: signer}
	statedb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	from := common.HexToAddress("0x0000000000000000000000000000000000000abc")
	statedb.SetNonce(from, 3, 0)
	to := common.HexToAddress("0x0000000000000000000000000000000000007006")
	msg := p.getSystemMessage(from, to, []byte{0xde, 0xad}, big.NewInt(1000))

	wrong := types.NewTransaction(3, to, big.NewInt(999), msg.GasLimit, msg.GasPrice.ToBig(), msg.Data)
	received := []*types.Transaction{wrong}
	var txs []*types.Transaction
	var receipts []*types.Receipt
	var used uint64
	err = p.applyTransaction(msg, statedb, &types.Header{Number: big.NewInt(1)}, nil, &txs, &receipts, &received, &used, systemTxImporting, nil)

	var mismatch *SystemTxMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("want *SystemTxMismatchError, got %T: %v", err, err)
	}
	if mismatch.Got != wrong {
		t.Fatalf("Got is not the received transaction")
	}
	if mismatch.Expected.Nonce() != 3 || mismatch.Expected.Value().Cmp(big.NewInt(1000)) != 0 || *mismatch.Expected.To() != to {
		t.Fatalf("Expected is not the generated transaction: nonce %d value %s to %s",
			mismatch.Expected.Nonce(), mismatch.Expected.Value(), mismatch.Expected.To())
	}
	if mismatch.ExpectedHash != signer.Hash(mismatch.Expected) {
		t.Fatalf("ExpectedHash is not the signer hash of Expected")
	}
	if len(txs) != 0 || len(received) != 1 {
		t.Fatalf("a mismatch must not consume or append: txs %d, received %d", len(txs), len(received))
	}
}

// TestImportSnapshotNormalisesLikeLoadSnapshot pins that a replay fixture's
// snapshot is normalised exactly as an on-disk checkpoint: IsSnake8Fork comes
// from the importing header's parent (Snake8 is active from genesis here), never
// from the blob, which in turn forces the Snake8 turn length; zero fields get
// loadSnapshot's defaults; FrequencyRLP never survives. It also pins that
// ExportSnapshot writes exactly the bytes store() does.
func TestImportSnapshotNormalisesLikeLoadSnapshot(t *testing.T) {
	f := newSnake8CacheFixture(t)
	snap := f.seedCache(t, []byte{0xc0})
	snap.BlockInterval = 0

	blob, err := f.engine.ExportSnapshot(f.parent.Hash())
	if err != nil {
		t.Fatal(err)
	}
	db := rawdb.NewMemoryDatabase()
	if err := snap.store(db); err != nil {
		t.Fatal(err)
	}
	stored, err := db.Get(append([]byte("parlia-"), snap.Hash[:]...))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(blob, stored) {
		t.Fatalf("ExportSnapshot differs from store():\n%s\n%s", blob, stored)
	}

	f.engine.recentSnaps.Remove(f.parent.Hash())
	if err := f.engine.ImportSnapshot(f.chain, f.candidateHeader(nil), blob); err != nil {
		t.Fatal(err)
	}
	got, ok := f.engine.recentSnaps.Get(f.parent.Hash())
	if !ok {
		t.Fatal("imported snapshot not cached")
	}
	want, err := loadSnapshot(f.engine.config, f.engine.signatures, db, snap.Hash, f.engine.ethAPI, true)
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsSnake8Fork || got.TurnLength != snake8TurnLength || got.BlockInterval != defaultBlockInterval || got.FrequencyRLP != nil {
		t.Fatalf("not normalised: IsSnake8Fork %v, TurnLength %d, BlockInterval %d, FrequencyRLP %x",
			got.IsSnake8Fork, got.TurnLength, got.BlockInterval, got.FrequencyRLP)
	}
	gotBlob, _ := got.persistedBlob()
	wantBlob, _ := want.persistedBlob()
	if !bytes.Equal(gotBlob, wantBlob) {
		t.Fatalf("ImportSnapshot and loadSnapshot disagree:\n%s\n%s", gotBlob, wantBlob)
	}

	// A snapshot of some other block is refused rather than cached under its hash.
	other := f.candidateHeader(nil)
	other.ParentHash = common.Hash{1}
	if err := f.engine.ImportSnapshot(f.chain, other, blob); err == nil {
		t.Fatal("imported a snapshot that is not of the header's parent")
	}
}
