package replay

import (
	"github.com/ethereum/go-ethereum/config"
	"github.com/ethereum/go-ethereum/params"
)

// MovedDragon8FixEpochConfig returns a copy of spicy's schedule whose
// dragon8FixTime is moved from the table epoch (1717582793) to the activation
// (1717585240), the change CLAUDE.md warns against (COR-257). Replaying spicy
// 25,167,796 under it stays on year 0 of the Dragon8Fix table while the chain
// moved to year 1, a mismatch that does not depend on the CPU (COR-317). Tests
// use it; the shared embedded config is never mutated.
func MovedDragon8FixEpochConfig() *params.ChainConfig {
	cfg := *config.SpicyGenesisConfig.Config
	moved := uint64(1717585240)
	cfg.Dragon8FixTime = &moved
	return &cfg
}
