package parlia

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	cmath "github.com/ethereum/go-ethereum/common/math"
)

// COR-317: fuzz the legacy Dragon8 import path (CLAUDE.md §2).
//
// On import, distributeIncoming takes the block's own inflationPct when it is a
// float value (a multiple of 1024) within 4 steps of this node's; anything else is
// a hard errDragon8LegacyDrift, and the rest of the deposit is still compared in
// full. Mining keeps this node's value whatever the received list holds.
// FuzzDistributeIncoming runs mining mode only, so this target is the tripwire
// for the mode gate, the tolerance and the hard failure.
//
// The oracle uses the golden literals 1024 and 4, never dragon8LegacyFloatStep
// or dragon8LegacyMaxDriftSteps, so moving a constant fails here.

const (
	legacyImportGoldenStep     = 1024
	legacyImportGoldenMaxSteps = 4
	legacyImportWindow         = spicyDragon8FixActive - spicyDragon8Time
)

// legacyImportSupply is Spicy's supply before block 14,670,010.
var legacyImportSupply = new(big.Int).Sub(
	cmath.MustParseBig256("8966962252287122347358109223"),
	cmath.MustParseBig256("73494713005506851787"))

// goldenLegacyAmount is the legacy per-block mint from golden literals: supply at
// percent*1e18 over 1e18, 100 and 10,512,000 blocks a year.
func goldenLegacyAmount(supply, pct *big.Int) *big.Int {
	amount := new(big.Int).Mul(supply, pct)
	amount.Div(amount, big.NewInt(1e18))
	amount.Div(amount, big.NewInt(100))
	return amount.Div(amount, big.NewInt(10_512_000))
}

func FuzzLegacyDragon8Import(f *testing.F) {
	// (seconds into the window, step offset, sub-step wei, extra minted wei, mining)
	f.Add(uint32(0), int8(0), uint16(0), uint8(0), false)
	f.Add(uint32(1000), int8(4), uint16(0), uint8(0), false)
	f.Add(uint32(2000), int8(-4), uint16(0), uint8(0), false)
	f.Add(uint32(3000), int8(5), uint16(0), uint8(0), false)
	f.Add(uint32(4000), int8(-5), uint16(0), uint8(0), false)
	f.Add(uint32(5000), int8(0), uint16(512), uint8(0), false)
	f.Add(uint32(6000), int8(1), uint16(0), uint8(1), false)
	f.Add(uint32(7000), int8(1), uint16(0), uint8(0), true)
	// Spicy 13,947,670, which arm64 computes 4 steps off the chain.
	f.Add(uint32(1715386167-spicyDragon8Time), int8(-4), uint16(0), uint8(0), false)

	h := newDistHarness(f)
	cfg := distChainConfig(distForkDragon8, spicyDragon8Time, 0, 0, 0)
	val := common.HexToAddress("0xbdbf08393b66130b4b243863150a265b2a5df642")

	f.Fuzz(func(t *testing.T, secs uint32, stepOffset int8, subStep uint16, extraWei uint8, mining bool) {
		blockTime := spicyDragon8Time + uint64(secs)%legacyImportWindow
		rem := int64(subStep) % legacyImportGoldenStep
		local := getInflationPct(blockTime - spicyDragon8Time)

		pct := new(big.Int).Add(local, big.NewInt(int64(stepOffset)*legacyImportGoldenStep+rem))
		amount := new(big.Int).Add(goldenLegacyAmount(legacyImportSupply, pct), big.NewInt(int64(extraWei)))
		received := legacyDepositTx(t, h.engine, 0, val, new(big.Int).Add(legacyImportSupply, amount), pct, amount)

		mode := systemTxImporting
		if mining {
			mode = systemTxMining
		}
		txs, err := runLegacyDragon8Block(t, h, cfg, blockTime, legacyImportSupply, val, received, mode)

		if mining {
			// The received list is ignored: the deposit carries this node's own pct.
			if err != nil {
				t.Fatalf("mining at %d: %v", blockTime, err)
			}
			if len(txs) != 1 {
				t.Fatalf("mining at %d: %d system txs, want the deposit alone", blockTime, len(txs))
			}
			args, err := h.engine.tokenomicsABI.Methods["deposit"].Inputs.Unpack(txs[0].Data()[4:])
			if err != nil {
				t.Fatalf("mining at %d: unpack deposit: %v", blockTime, err)
			}
			wantAmount := goldenLegacyAmount(legacyImportSupply, local)
			if got := args[2].(*big.Int); got.Cmp(local) != 0 {
				t.Fatalf("mining at %d: deposit carries pct %s, this node computes %s (block offered %s)", blockTime, got, local, pct)
			}
			if txs[0].Value().Cmp(wantAmount) != 0 {
				t.Fatalf("mining at %d: deposit mints %s, want %s", blockTime, txs[0].Value(), wantAmount)
			}
			if got := args[1].(*big.Int); got.Cmp(new(big.Int).Add(legacyImportSupply, wantAmount)) != 0 {
				t.Fatalf("mining at %d: deposit reports new supply %s, want %s + %s", blockTime, got, legacyImportSupply, wantAmount)
			}
			return
		}

		inTolerance := rem == 0 && stepOffset >= -legacyImportGoldenMaxSteps && stepOffset <= legacyImportGoldenMaxSteps
		switch {
		case !inTolerance:
			if !errors.Is(err, errDragon8LegacyDrift) {
				t.Fatalf("import at %d, offset %d steps + %d wei: err = %v, want errDragon8LegacyDrift", blockTime, stepOffset, rem, err)
			}
		case extraWei != 0:
			var mismatch *SystemTxMismatchError
			if !errors.As(err, &mismatch) {
				t.Fatalf("import at %d, offset %d steps, %d extra wei: err = %v, want a SystemTxMismatchError", blockTime, stepOffset, extraWei, err)
			}
		default:
			if err != nil {
				t.Fatalf("import at %d, offset %d steps: rejected: %v", blockTime, stepOffset, err)
			}
			if len(txs) != 1 || txs[0].Hash() != received.Hash() {
				t.Fatalf("import at %d, offset %d steps: rebuilt %v, want the block's deposit %s", blockTime, stepOffset, txs, received.Hash())
			}
		}
	})
}
