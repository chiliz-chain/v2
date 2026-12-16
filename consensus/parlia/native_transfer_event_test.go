package parlia

import (
	"math/big"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/systemcontract"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// TestNativeTransferEventSystemTransferLogs checks that the Dragon8Fix Tokenomics deposit,
// which runs as a system transaction outside the normal state transition, emits
// the EIP-7708 transfer log once NativeTransferEvent activates and not one second earlier.
//
// The block is built in mining mode and the resulting deposit is then replayed
// in importing mode against a fresh state, the way block import consumes the
// block's system transactions. Both paths must produce identical logs, and the
// active case must carry exactly one 7708 Transfer log on the deposit receipt.
func TestNativeTransferEventSystemTransferLogs(t *testing.T) {
	h := newDistHarness(t)

	coinbase := h.addrs[0]
	val := h.addrs[1]
	headerTime := distBase + 3600
	parentTime := headerTime - 1

	for _, tc := range []struct {
		name                string
		nativeTransferEvent uint64
		want                bool
	}{
		{"active", headerTime, true},
		{"before", headerTime + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := distChainConfig(distForkDragon8Fix, 0, distBase, 0, 0)
			cfg.NativeTransferEventTime = &tc.nativeTransferEvent

			h.engine.chainConfig = cfg
			h.backend.config = cfg
			h.backend.supply = new(big.Int)
			h.backend.queries = nil
			h.engine.Authorize(coinbase, nil, distSignerFn(h.keys[0], h.engine.signer))

			parent := &types.Header{
				Number:     big.NewInt(distBlockNumber - 1),
				Time:       parentTime,
				Difficulty: big.NewInt(2),
				GasLimit:   distGasLimit,
				Extra:      make([]byte, extraVanity),
			}
			header := &types.Header{
				Number:     big.NewInt(distBlockNumber),
				ParentHash: parent.Hash(),
				Time:       headerTime,
				Coinbase:   coinbase,
				Difficulty: big.NewInt(2),
				GasLimit:   distGasLimit,
				BaseFee:    big.NewInt(distBaseFee),
				Extra:      make([]byte, extraVanity),
			}
			h.backend.header = parent
			reader := &prepareTestChainReader{
				config:  cfg,
				genesis: parent,
				headers: map[common.Hash]*types.Header{parent.Hash(): parent},
			}
			cx := chainContext{ChainHeaderReader: reader, parlia: h.engine}

			minedTxs, minedReceipts := nativeTransferEventDepositBlock(t, h, header, cx, val, systemTxMining, nil)

			// Feed the mined system transactions back through the import path,
			// which must consume them and reproduce the same logs.
			received := append([]*types.Transaction(nil), minedTxs...)
			importedTxs, importedReceipts := nativeTransferEventDepositBlock(t, h, header, cx, val, systemTxImporting, &received)
			if len(received) != 0 {
				t.Fatalf("import left %d system txs unconsumed, want 0", len(received))
			}
			if len(importedTxs) != len(minedTxs) {
				t.Fatalf("import produced %d system txs, mining produced %d", len(importedTxs), len(minedTxs))
			}

			minedLogs := ethTransferLogs(minedReceipts)
			importedLogs := ethTransferLogs(importedReceipts)
			if !reflect.DeepEqual(minedLogs, importedLogs) {
				t.Fatalf("mining and import transfer logs differ:\n mining:   %v\n importing: %v", minedLogs, importedLogs)
			}

			if !tc.want {
				if len(minedLogs) != 0 {
					t.Fatalf("before NativeTransferEvent: %d transfer logs present, want 0", len(minedLogs))
				}
				return
			}

			// Locate the Tokenomics deposit and check exactly one Transfer log
			// on its receipt, with the amount carried by the deposit tx.
			depositIndex := -1
			for i, tx := range minedTxs {
				if tx.To() != nil && *tx.To() == systemcontract.TokenomicsContractAddress {
					depositIndex = i
				}
			}
			if depositIndex < 0 {
				t.Fatalf("no Tokenomics deposit among %d system txs", len(minedTxs))
			}
			if len(minedLogs) != 1 {
				t.Fatalf("block has %d 7708 Transfer logs, want exactly 1 (the deposit)", len(minedLogs))
			}
			deposit := minedTxs[depositIndex]
			depositLogs := ethTransferLogs([]*types.Receipt{minedReceipts[depositIndex]})
			if len(depositLogs) != 1 {
				t.Fatalf("Tokenomics deposit receipt has %d 7708 Transfer logs, want exactly 1", len(depositLogs))
			}
			log := depositLogs[0]
			if len(log.Topics) != 3 {
				t.Fatalf("transfer log has %d topics, want 3", len(log.Topics))
			}
			if log.Topics[1] != common.BytesToHash(coinbase.Bytes()) {
				t.Fatalf("transfer log from %s, want coinbase %s", log.Topics[1], coinbase)
			}
			if log.Topics[2] != common.BytesToHash(systemcontract.TokenomicsContractAddress.Bytes()) {
				t.Fatalf("transfer log to %s, want Tokenomics %s", log.Topics[2], systemcontract.TokenomicsContractAddress)
			}
			if want := common.BigToHash(deposit.Value()).Bytes(); !reflect.DeepEqual(log.Data, want) {
				t.Fatalf("transfer log Data = %x, want deposit value %x", log.Data, want)
			}
		})
	}
}

// nativeTransferEventDepositBlock runs distributeIncoming for one block mode against a fresh
// empty state, returning the system transactions and receipts it produced.
func nativeTransferEventDepositBlock(t *testing.T, h *distHarness, header *types.Header, cx chainContext, val common.Address, mode systemTxMode, received *[]*types.Transaction) ([]*types.Transaction, []*types.Receipt) {
	t.Helper()
	sdb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	ledger := &mintLedger{StateDB: sdb}

	var (
		txs      []*types.Transaction
		receipts []*types.Receipt
		usedGas  uint64
	)
	if err := h.engine.distributeIncoming(val, ledger, header, cx, &txs, &receipts, received, &usedGas, mode, nil); err != nil {
		t.Fatalf("distributeIncoming (%d): %v", mode, err)
	}
	return txs, receipts
}

// ethTransferLogs returns every EIP-7708 Transfer log in receipts.
func ethTransferLogs(receipts []*types.Receipt) []*types.Log {
	var out []*types.Log
	for _, receipt := range receipts {
		for _, log := range receipt.Logs {
			if log.Address == params.SystemAddress && len(log.Topics) > 0 && log.Topics[0] == params.EthTransferLogEvent {
				out = append(out, log)
			}
		}
	}
	return out
}
