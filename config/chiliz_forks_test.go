package config

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/core/forkid"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// TestEmbeddedChilizForkSchedules checks the three shipped network configs for
// the fork-ordering relations that CheckConfigForkOrder does not enforce on
// Chiliz forks (COR-218 tracks adding them). It lives here rather than next to
// FuzzChilizForkRules in params because config imports core, which imports
// params — loading the embedded genesis from params would be an import cycle.
//
// Snake8Fix ⇒ Snake8 must hold everywhere: post-Snake8Fix verification
// recomputes bytes that only exist in Snake8-format headers.
//
// Dragon8Fix ⇒ Dragon8 holds wherever Dragon8 is scheduled (spicy replays a
// dragon8Time → dragon8FixTime window). Mainnet is the deliberate exception:
// it schedules dragon8FixTime with dragon8Time absent (CLAUDE.md section 2,
// COR-184), because distributeIncoming branches on IsDragon8Fix first and the
// pre-fix schedule never ran there. That exception is pinned to chain 88888
// only, so it cannot spread to another network unnoticed.
//
// Snake8Fix and DeployerProxySunset must be scheduled more than two block
// periods apart, so that at normal block cadence the two activations do not
// share a boundary window (COR-225). This is a scheduling rule, not a runtime
// guarantee: after a halt spanning both timestamps, the first resumed block is
// stamped with wall-clock time and the two can still activate on consecutive
// blocks.
func TestEmbeddedChilizForkSchedules(t *testing.T) {
	networks := []struct {
		name    string
		chainID int64
		cfg     *params.ChainConfig
		// dragon8FixWithoutDragon8 documents the mainnet exception described above.
		dragon8FixWithoutDragon8 bool
	}{
		{"chiliz", 88888, ChilizMainnetGenesisConfig.Config, true},
		{"spicy", 88882, SpicyGenesisConfig.Config, false},
		{"scoville", 88880, ScovilleGenesisConfig.Config, false},
	}

	for _, n := range networks {
		t.Run(n.name, func(t *testing.T) {
			cfg := n.cfg
			if cfg == nil || cfg.ChainID == nil || cfg.ChainID.Int64() != n.chainID {
				t.Fatalf("embedded config chain id = %v, want %d", cfg.ChainID, n.chainID)
			}
			if cfg.Parlia == nil {
				t.Fatalf("embedded config has no Parlia section")
			}
			if err := cfg.CheckConfigForkOrder(); err != nil {
				t.Fatalf("CheckConfigForkOrder: %v", err)
			}

			hasDragon8FixOnly := cfg.Dragon8FixTime != nil && cfg.Dragon8Time == nil
			if hasDragon8FixOnly != n.dragon8FixWithoutDragon8 {
				t.Fatalf("dragon8FixTime-without-dragon8Time = %v, want %v (dragon8Time=%v dragon8FixTime=%v)",
					hasDragon8FixOnly, n.dragon8FixWithoutDragon8, deref(cfg.Dragon8Time), deref(cfg.Dragon8FixTime))
			}
			if cfg.Snake8FixTime != nil && cfg.Snake8Time == nil {
				t.Fatalf("snake8FixTime=%d scheduled without snake8Time", *cfg.Snake8FixTime)
			}
			// Snake8Fix is gated on parent.Time and DeployerProxySunset on the
			// block's own time, so a shared timestamp activates them one block
			// apart and puts two changes in a two-block boundary window
			// (COR-225). At normal cadence, timestamps within a couple of block
			// periods of each other collapse into the same window, so require
			// more than two periods between them, in either order. A halt that
			// spans both timestamps defeats any gap; that is accepted.
			if cfg.Snake8FixTime != nil && cfg.DeployerProxySunsetTime != nil {
				a, b := *cfg.Snake8FixTime, *cfg.DeployerProxySunsetTime
				gap := max(a, b) - min(a, b)
				if gap <= 2*cfg.Parlia.Period {
					t.Fatalf("snake8FixTime=%d and deployerProxySunsetTime=%d are %ds apart, want more than %ds (two block periods)",
						a, b, gap, 2*cfg.Parlia.Period)
				}
			}

			// Probe every scheduled fork time and its neighbours. Block forks
			// are irrelevant to the time-fork implications, so the block number
			// is pinned far past every scheduled height.
			num := new(big.Int).SetUint64(1 << 40)
			for _, ts := range probeTimestamps(cfg) {
				rules := cfg.Rules(num, false, ts)

				if rules.Snake8Fix && !rules.Snake8 {
					t.Fatalf("t=%d: Snake8Fix active without Snake8", ts)
				}
				if rules.Snake8Fix != cfg.IsSnake8Fix(ts) || rules.Snake8 != cfg.IsSnake8(ts) {
					t.Fatalf("t=%d: Snake8 rules/helpers disagree (rules %v/%v, helpers %v/%v)",
						ts, rules.Snake8, rules.Snake8Fix, cfg.IsSnake8(ts), cfg.IsSnake8Fix(ts))
				}
				if rules.Dragon8Fix != cfg.IsDragon8Fix(ts) || rules.Dragon8 != cfg.IsDragon8(ts) {
					t.Fatalf("t=%d: Dragon8 rules/helpers disagree (rules %v/%v, helpers %v/%v)",
						ts, rules.Dragon8, rules.Dragon8Fix, cfg.IsDragon8(ts), cfg.IsDragon8Fix(ts))
				}
				if !n.dragon8FixWithoutDragon8 && rules.Dragon8Fix && !rules.Dragon8 {
					t.Fatalf("t=%d: Dragon8Fix active without Dragon8", ts)
				}
				if n.dragon8FixWithoutDragon8 && rules.Dragon8 {
					t.Fatalf("t=%d: Dragon8 active on a network that schedules only Dragon8Fix", ts)
				}
				// Amsterdam is never scheduled on Chiliz, so this fork's log
				// flag must track NativeTransferEvent alone.
				if rules.EthTransferLogs != cfg.IsNativeTransferEvent(ts) {
					t.Fatalf("t=%d: EthTransferLogs=%v but IsNativeTransferEvent=%v", ts, rules.EthTransferLogs, cfg.IsNativeTransferEvent(ts))
				}
			}
		})
	}
}

// TestSpicyDragon8FixActivation pins COR-257 on the real embedded Spicy config.
// dragon8FixTime stays 1717582793: it is the epoch the Dragon8Fix table's years
// count from and part of Spicy's fork ID, so moving it would shift both. The
// activation (block 14,670,432) is stated by dragon8FixActivation instead.
func TestSpicyDragon8FixActivation(t *testing.T) {
	cfg := SpicyGenesisConfig.Config
	if cfg.Dragon8FixTime == nil || *cfg.Dragon8FixTime != 1717582793 {
		t.Fatalf("spicy dragon8FixTime = %v, want 1717582793 (table epoch and fork ID; never move it)", deref(cfg.Dragon8FixTime))
	}
	if cfg.Dragon8FixActivation == nil || *cfg.Dragon8FixActivation != 1717585240 {
		t.Fatalf("spicy dragon8FixActivation = %v, want 1717585240 (block 14,670,432)", deref(cfg.Dragon8FixActivation))
	}
	for name, c := range map[string]*params.ChainConfig{"chiliz": ChilizMainnetGenesisConfig.Config, "scoville": ScovilleGenesisConfig.Config} {
		if c.Dragon8FixActivation != nil {
			t.Errorf("%s dragon8FixActivation = %d, want unset (activation = dragon8FixTime)", name, *c.Dragon8FixActivation)
		}
	}
	if cfg.IsDragon8Fix(1717585236) {
		t.Errorf("IsDragon8Fix(1717585236) = true; block 14,670,431 ran legacy Dragon8")
	}
	if !cfg.IsDragon8Fix(1717585240) {
		t.Errorf("IsDragon8Fix(1717585240) = false; block 14,670,432 ran Dragon8Fix")
	}
}

// TestDragon8FixActivationNotInForkID: core/forkid reflects every ChainConfig
// field ending in "Time" or "Block" into the fork ID. dragon8FixActivation must
// stay out of it (COR-257): the activation was never a fork boundary on the
// wire, and adding one would split Spicy's handshake from every deployed node.
func TestDragon8FixActivationNotInForkID(t *testing.T) {
	genesis := SpicyGenesisConfig.ToBlock()
	with := SpicyGenesisConfig.Config
	without := *with
	without.Dragon8FixActivation = nil
	for _, ts := range []uint64{1717582792, 1717582793, 1717585236, 1717585240, 1717585241, 1900000000} {
		got, want := forkid.NewID(with, genesis, 40_000_000, ts), forkid.NewID(&without, genesis, 40_000_000, ts)
		if got != want {
			t.Errorf("t=%d: fork ID %x/%d with dragon8FixActivation, %x/%d without", ts, got.Hash, got.Next, want.Hash, want.Next)
		}
	}
}

// TestNativeTransferEventInForkID pins both halves of NativeTransferEvent's fork-ID behaviour.
//
// NativeTransferEventTime is reflected into the fork ID because core/forkid/forkid.go
// gatherForks reflects over every `*uint64` field whose name ends in "Time"
// (forkid.go:281, `strings.HasSuffix(field.Name, "Time")`). A field named
// without that suffix is silently invisible on the wire — this test is what
// catches such a rename, because the with-NativeTransferEvent ID below would no longer
// differ from the unscheduled one.
//
// Before activation, a scheduled network must keep the hash develop produced
// before NativeTransferEvent existed and announce the activation as Next, so
// not-yet-upgraded peers stay compatible until the fork. The literals are
// golden: the pre-activation hashes were computed on develop (ce5ae3cde) with
// head=1<<40, and spicy's post-activation hash when its activation was
// scheduled. Never derive them in the test.
func TestNativeTransferEventInForkID(t *testing.T) {
	const (
		head                = uint64(1) << 40
		later               = uint64(2_000_000_000)
		nativeTransferEvent = uint64(2_000_000_000)
	)
	shipped := []struct {
		name    string
		config  *params.ChainConfig
		genesis *types.Block
		// activation is the shipped NativeTransferEventTime, 0 if unscheduled.
		activation uint64
		before     forkid.ID
		after      forkid.ID
	}{
		{
			name:    "chiliz",
			config:  ChilizMainnetGenesisConfig.Config,
			genesis: ChilizMainnetGenesisConfig.ToBlock(),
			before:  forkid.ID{Hash: [4]byte{0xab, 0xcd, 0x6c, 0x39}},
			after:   forkid.ID{Hash: [4]byte{0xab, 0xcd, 0x6c, 0x39}},
		},
		{
			name:       "spicy",
			config:     SpicyGenesisConfig.Config,
			genesis:    SpicyGenesisConfig.ToBlock(),
			activation: 1797498000,
			before:     forkid.ID{Hash: [4]byte{0x49, 0x98, 0xaa, 0xa8}, Next: 1797498000},
			after:      forkid.ID{Hash: [4]byte{0xb7, 0xcf, 0x63, 0x74}},
		},
	}
	for _, n := range shipped {
		t.Run(n.name, func(t *testing.T) {
			beforeTime := later
			if n.activation != 0 {
				beforeTime = n.activation - 1
			}
			if got := forkid.NewID(n.config, n.genesis, head, beforeTime); got != n.before {
				t.Fatalf("shipped %s fork ID at t=%d = %x/%d, want golden %x/%d", n.name, beforeTime, got.Hash, got.Next, n.before.Hash, n.before.Next)
			}
			if got := forkid.NewID(n.config, n.genesis, head, later); got != n.after {
				t.Fatalf("shipped %s fork ID at t=%d = %x/%d, want golden %x/%d", n.name, later, got.Hash, got.Next, n.after.Hash, n.after.Next)
			}
			unscheduled := *n.config
			unscheduled.NativeTransferEventTime = nil
			withNativeTransferEvent := *n.config
			withNativeTransferEvent.NativeTransferEventTime = new(uint64)
			*withNativeTransferEvent.NativeTransferEventTime = nativeTransferEvent
			base := forkid.NewID(&unscheduled, n.genesis, head, later)
			if id := forkid.NewID(&withNativeTransferEvent, n.genesis, head, later); id == base {
				t.Fatalf("%s fork ID unchanged by NativeTransferEventTime: %x/%d", n.name, id.Hash, id.Next)
			}
		})
	}
}

// probeTimestamps returns every scheduled Chiliz fork time and its ±1 neighbours.
func probeTimestamps(cfg *params.ChainConfig) []uint64 {
	var out []uint64
	for _, ft := range []*uint64{
		cfg.Dragon8Time, cfg.Dragon8FixTime, cfg.Dragon8FixActivation, cfg.Snake8Time, cfg.Snake8FixTime,
		cfg.Pepper8Time, cfg.Pipe8Time, cfg.DeployerProxySunsetTime, cfg.NativeTransferEventTime,
	} {
		if ft == nil {
			continue
		}
		if *ft > 0 {
			out = append(out, *ft-1)
		}
		out = append(out, *ft, *ft+1)
	}
	return out
}

func deref(t *uint64) any {
	if t == nil {
		return nil
	}
	return *t
}

// TestEmbeddedLiveForkTimes pins the activation timestamps of the Chiliz time
// forks that are already live on each network. Unlike a rollout, these can
// never move again: every node replays blocks produced under them, so a
// missing or shifted key is a consensus break on sync, not a scheduling
// choice. The golden literals come from the public chiliz-chain/v2 repo, whose
// build the fleet runs, not from this repo — COR-363 found spicy's pepper8Time
// had been absent here since the fork activated, so a private build would
// skip the Pepper8 mint and fork off spicy at that block. nil means "never
// scheduled on that network".
func TestEmbeddedLiveForkTimes(t *testing.T) {
	u64 := func(v uint64) *uint64 { return &v }
	networks := []struct {
		name                                        string
		cfg                                         *params.ChainConfig
		dragon8, dragon8Fix, snake8, pepper8, pipe8 *uint64
	}{
		// Mainnet schedules dragon8FixTime without dragon8Time (COR-184).
		// dragon8Fix 2024-06-17 08:00, pepper8 2025-09-09 09:30,
		// snake8 2025-10-14 09:00 UTC.
		{"chiliz", ChilizMainnetGenesisConfig.Config,
			nil, u64(1718611200), u64(1760432400), u64(1757410200), nil},
		// dragon8 2024-04-29 09:10, dragon8Fix 2024-06-05 10:19,
		// pepper8 2025-07-22 13:30, snake8 2025-08-12 09:30 UTC.
		{"spicy", SpicyGenesisConfig.Config,
			u64(1714381800), u64(1717582793), u64(1754991000), u64(1753191000), nil},
		{"scoville", ScovilleGenesisConfig.Config, nil, nil, nil, nil, nil},
	}
	for _, n := range networks {
		t.Run(n.name, func(t *testing.T) {
			for _, f := range []struct {
				key       string
				got, want *uint64
			}{
				{"dragon8Time", n.cfg.Dragon8Time, n.dragon8},
				{"dragon8FixTime", n.cfg.Dragon8FixTime, n.dragon8Fix},
				{"snake8Time", n.cfg.Snake8Time, n.snake8},
				{"pepper8Time", n.cfg.Pepper8Time, n.pepper8},
				{"pipe8Time", n.cfg.Pipe8Time, n.pipe8},
			} {
				if (f.got == nil) != (f.want == nil) || (f.got != nil && *f.got != *f.want) {
					t.Errorf("%s = %v, want %v", f.key, deref(f.got), deref(f.want))
				}
			}
		})
	}
}

// TestEmbeddedRolloutForkTimes pins the activation timestamps of the forks that
// are being rolled out network by network (COR-198 Snake8Fix, COR-225
// DeployerProxySunset). The expected values are golden literals taken from the
// rollout tickets, not read back from the embedded files, so an accidental edit
// or a merge that drops or moves a key fails here instead of shipping a
// different activation time to the fleet. nil means "not scheduled".
func TestEmbeddedRolloutForkTimes(t *testing.T) {
	u64 := func(v uint64) *uint64 { return &v }
	networks := []struct {
		name                    string
		cfg                     *params.ChainConfig
		snake8FixTime           *uint64
		deployerProxySunsetTime *uint64
		nativeTransferEventTime *uint64
	}{
		{"chiliz", ChilizMainnetGenesisConfig.Config, nil, nil, nil},
		// COR-227 sunset: Thu 2026-10-08 08:00 UTC; COR-200 Snake8Fix two
		// hours later, 10:00 UTC. NativeTransferEvent: Thu 2026-12-17 09:00 UTC.
		{"spicy", SpicyGenesisConfig.Config, u64(1791453600), u64(1791446400), u64(1797498000)},
		{"scoville", ScovilleGenesisConfig.Config, nil, nil, nil},
	}
	for _, n := range networks {
		t.Run(n.name, func(t *testing.T) {
			for _, f := range []struct {
				key       string
				got, want *uint64
			}{
				{"snake8FixTime", n.cfg.Snake8FixTime, n.snake8FixTime},
				{"deployerProxySunsetTime", n.cfg.DeployerProxySunsetTime, n.deployerProxySunsetTime},
				{"nativeTransferEventTime", n.cfg.NativeTransferEventTime, n.nativeTransferEventTime},
			} {
				if (f.got == nil) != (f.want == nil) || (f.got != nil && *f.got != *f.want) {
					t.Errorf("%s = %v, want %v", f.key, deref(f.got), deref(f.want))
				}
			}
		})
	}
}
