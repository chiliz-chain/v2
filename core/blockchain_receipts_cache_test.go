// Copyright 2026 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package core

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
)

// TestCacheReceiptsEffectiveGasPrice checks that receipts cached at block
// import report the same effectiveGasPrice as receipts derived from the
// database, including zero-gas-price system transactions, which are priced
// below the base fee.
func TestCacheReceiptsEffectiveGasPrice(t *testing.T) {
	var (
		baseFee = big.NewInt(2_500_000_000_000)
		to      = common.HexToAddress("0x0000000000000000000000000000000000007006")
		txs     = types.Transactions{
			types.NewTx(&types.LegacyTx{To: &to, GasPrice: big.NewInt(0)}),
			types.NewTx(&types.LegacyTx{To: &to, GasPrice: big.NewInt(2_500_000_000_001)}),
			types.NewTx(&types.DynamicFeeTx{To: &to, GasFeeCap: big.NewInt(5_000_000_000_000), GasTipCap: big.NewInt(7)}),
		}
		want = []*big.Int{
			big.NewInt(0),
			big.NewInt(2_500_000_000_001),
			big.NewInt(2_500_000_000_007),
		}
	)
	header := &types.Header{Number: big.NewInt(1), BaseFee: baseFee}
	block := types.NewBlock(header, &types.Body{Transactions: txs}, nil, trie.NewStackTrie(nil))

	cached := types.Receipts{{}, {}, {}}
	bc := &BlockChain{receiptsCache: lru.NewCache[common.Hash, []*types.Receipt](1)}
	bc.cacheReceipts(block.Hash(), cached, block)

	derived := types.Receipts{{}, {}, {}}
	if err := derived.DeriveFields(params.TestChainConfig, block.Hash(), block.NumberU64(), block.Time(), block.BaseFee(), nil, txs); err != nil {
		t.Fatalf("failed to derive receipt fields: %v", err)
	}
	for i := range txs {
		if cached[i].EffectiveGasPrice.Cmp(want[i]) != 0 {
			t.Errorf("tx %d: cached effectiveGasPrice = %v, want %v", i, cached[i].EffectiveGasPrice, want[i])
		}
		if cached[i].EffectiveGasPrice.Cmp(derived[i].EffectiveGasPrice) != 0 {
			t.Errorf("tx %d: cached effectiveGasPrice = %v, derived from database = %v", i, cached[i].EffectiveGasPrice, derived[i].EffectiveGasPrice)
		}
	}
}
