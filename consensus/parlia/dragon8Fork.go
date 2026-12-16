package parlia

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
)

// Legacy Dragon8 (Spicy blocks 13,614,088-14,670,431) mints through getInflationPct,
// whose float64 result depends on the CPU: math.Exp is assembly on amd64 and arm64,
// amd64 picks an FMA or non-FMA path at runtime, and arm64 fuses multiply-adds at
// compile time (as does amd64 under GOAMD64=v3, which our builds do not set). A
// re-sync on a different float path than the producer's rebuilds a different
// deposit(validator, newTotalSupply, inflationPct) and condemns a valid block.
//
// So on import the block's own inflationPct is used, after checking it is one a
// real float path could produce from the same timestamp (COR-317). Only that one
// field comes from the block: blockAmount and newTotalSupply are still recomputed
// from our own Tokenomics supply read, and applyTransaction still compares the
// whole rebuilt transaction, so the block can move the mint by the tolerance and
// no further. The tolerance is measured on arm64 and amd64 with and without FMA;
// TestDragon8LegacyWholeWindow checks every block of the window against this build.
const (
	// dragon8LegacyFloatStep is the spacing of getInflationPct's results across the
	// whole legacy window. They are int64(float64*1e18) in [2^62, 2^63)
	// (TestDragon8LegacyWindowInFloatStepRange), where one float64 step is 2^10, so
	// every value a CPU can produce is a multiple of it.
	dragon8LegacyFloatStep = 1 << 10

	// dragon8LegacyMaxDriftSteps is the largest drift between float paths, measured
	// per second over the whole window on arm64, amd64 with and without FMA, and the
	// pure-Go math.Exp: every pair stays within 4 steps. Spicy's deposits match the
	// amd64 FMA path exactly; arm64 sits up to 4 steps off it. No headroom is added.
	dragon8LegacyMaxDriftSteps = 4
)

var (
	dragon8LegacyStep     = big.NewInt(dragon8LegacyFloatStep)
	dragon8LegacyMaxDrift = big.NewInt(dragon8LegacyMaxDriftSteps * dragon8LegacyFloatStep)

	errDragon8LegacyDrift = errors.New("legacy Dragon8 inflationPct outside the float-drift tolerance")

	// dragon8LegacyDriftCounter counts imported legacy deposits whose inflationPct
	// differed from this node's and that then passed the full deposit comparison: each
	// one would have been rejected before COR-317. distributeIncoming increments it
	// once distributeToTokenomics accepts the deposit, so a drifted block that fails
	// verification is not counted, and a block imported again (after a restart or a
	// reorg) is counted again.
	dragon8LegacyDriftCounter = metrics.NewRegisteredCounter("parlia/dragon8/legacydrift", nil)
)

// legacySupplyForBlock is the integer half of the legacy Dragon8 mint: the per-block
// share of lastSupply at inflationPct (percent*1e18) over 10,512,000 blocks a year.
func legacySupplyForBlock(lastSupply, inflationPct *big.Int) *big.Int {
	newIntroducedSupply := new(big.Int).Mul(lastSupply, inflationPct)
	newIntroducedSupply.Div(newIntroducedSupply, big.NewInt(1e18))
	newIntroducedSupply.Div(newIntroducedSupply, big.NewInt(100))             // inflPct is percent*1e18
	return newIntroducedSupply.Div(newIntroducedSupply, big.NewInt(10512000)) // 10512000 blocks = ~1y
}

// legacyInflationPct returns the inflationPct an imported legacy Dragon8 block is
// verified with: the one carried by its Tokenomics deposit when that is within the
// float-drift tolerance of local, and local otherwise. It only peeks at the next
// received transaction; when that is not a well-formed deposit, local is returned
// and applyTransaction reports the mismatch as before. A drift beyond the
// tolerance, or a value no float path can produce, is a hard error.
func (p *Parlia) legacyInflationPct(local *big.Int, receivedTxs *[]*types.Transaction, header *types.Header) (*big.Int, error) {
	if receivedTxs == nil || len(*receivedTxs) == 0 || (*receivedTxs)[0] == nil {
		return local, nil
	}
	tx := (*receivedTxs)[0]
	data := tx.Data()
	if !p.IsTokenomicsDeposit(tx.To(), data) {
		return local, nil
	}
	args, err := p.tokenomicsABI.Methods["deposit"].Inputs.Unpack(data[len(tokenomicsDepositSelector):])
	if err != nil {
		return local, nil
	}
	// Argument order as packed by distributeToTokenomics: validator, newTotalSupply, inflationPct.
	got, ok := args[2].(*big.Int)
	if !ok {
		return local, nil
	}

	diff := new(big.Int).Sub(got, local)
	if diff.Sign() == 0 {
		return local, nil
	}
	steps := new(big.Int).Quo(diff, dragon8LegacyStep)
	if new(big.Int).Rem(got, dragon8LegacyStep).Sign() != 0 || diff.CmpAbs(dragon8LegacyMaxDrift) > 0 {
		return nil, fmt.Errorf("%w: block %d carries %s, this node computes %s: off by %s (~%s steps of %d, tolerance %d steps)",
			errDragon8LegacyDrift, header.Number, got, local, diff, steps, dragon8LegacyFloatStep, dragon8LegacyMaxDriftSteps)
	}
	log.Debug("Legacy Dragon8 inflationPct candidate taken from the block, pending the full deposit comparison (COR-317)",
		"number", header.Number, "block", got, "local", local, "steps", steps)
	return got, nil
}
