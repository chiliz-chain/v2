package main

// --full: whole-block replay (COR-313). Where the default mode re-runs single
// transactions and compares gas, this re-runs each block the way an importing node
// does, with this build's code and compiled-in fork schedule, and lists every
// difference: header checks, per-transaction status/gas/logs, the system
// transactions Finalize generates (decoded), block gas/bloom/receipt root/state
// root, and every touched account and slot. All it needs is an RPC endpoint; every
// answer it uses is verified against the chain's own hashes (internal/replay).

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/common/systemcontract"
	"github.com/ethereum/go-ethereum/internal/replay"
	"github.com/ethereum/go-ethereum/rpc"
)

// Exit codes of --full. 2 is distinct so a bisect wrapper can map it to "skip".
const (
	exitMatch     = 0
	exitMismatch  = 1
	exitUnchecked = 2
)

func runFull(ctx context.Context, opts options, out io.Writer) int {
	fail := func(format string, args ...interface{}) int {
		fmt.Fprintf(out, "error: "+format+"\n", args...)
		return exitUnchecked
	}
	client, err := rpc.DialContext(ctx, opts.rpcURL)
	if err != nil {
		return fail("dial %s: %v", opts.rpcURL, err)
	}
	defer client.Close()

	var clientVersion string
	if err := call(ctx, client, &clientVersion, "web3_clientVersion"); err != nil {
		return fail("web3_clientVersion: %v", err)
	}
	var chainID hexutil.Big
	if err := call(ctx, client, &chainID, "eth_chainId"); err != nil {
		return fail("eth_chainId: %v", err)
	}
	genesis := opts.genesis
	if genesis == "" {
		if genesis, err = replay.GenesisForChainID(chainID.ToInt().Uint64()); err != nil {
			return fail("%v; pass --genesis to override", err)
		}
	}
	head, err := blockNumber(ctx, client)
	if err != nil {
		return fail("%v", err)
	}
	fmt.Fprintf(out, "history from %s (%s), chain id %s, head %d\nwhole-block replay with the rules in this build, %s fork schedule\n\n",
		opts.rpcURL, clientVersion, chainID.ToInt(), head, genesis)

	targets, err := fullTargets(ctx, client, opts, head)
	if err != nil {
		return fail("%v", err)
	}
	if len(targets) == 0 {
		return fail("nothing to check: pass --block, --from/--to, --upgrades or --governance")
	}

	workers := max(1, min(opts.workers, len(targets)))
	codes := replay.NewCodeCache()
	checkers := make([]*replay.Checker, workers)
	src := replay.NewRPCSource(client).WithSnapshots(opts.testSnapshots) // safe to share
	for i := range checkers {
		if checkers[i], err = replay.NewChecker(ctx, src, genesis, opts.testConfig, codes); err != nil {
			return fail("%v", err)
		}
		// The preflight is the endpoint-requirements check: header 0 must be this
		// build's genesis, and eth_getProof must answer for a historical block.
		probe := uint64(0)
		if i == 0 {
			probe = targets[0]
		}
		if err := checkers[i].Preflight(probe); err != nil {
			return fail("preflight: %v", err)
		}
		checkers[i].Record = opts.saveFixture != ""
	}
	fmt.Fprintf(out, "checking %d block(s) with %d worker(s)\n\n", len(targets), workers)

	var (
		mu        sync.Mutex
		reports   []*replay.BlockReport
		unsaved   []uint64
		wg        sync.WaitGroup
		start     = time.Now()
		chunkSize = (len(targets) + workers - 1) / workers
	)
	for w := 0; w < workers; w++ {
		lo := w * chunkSize
		if lo >= len(targets) {
			break
		}
		hi := min(lo+chunkSize, len(targets))
		wg.Add(1)
		go func(checker *replay.Checker, blocks []uint64) {
			defer wg.Done()
			for _, n := range blocks {
				rep := checker.CheckBlock(n)
				var saved string
				var saveErr error
				if f := checker.LastFixture; f != nil {
					path := filepath.Join(opts.saveFixture, fmt.Sprintf("%s_%d.json.gz", genesis, n))
					if saveErr = os.MkdirAll(opts.saveFixture, 0o755); saveErr == nil {
						if saveErr = f.Save(path); saveErr == nil {
							saved = path
						}
					}
				}
				mu.Lock()
				rep.Format(out, opts.verbose)
				if saved != "" {
					fmt.Fprintf(out, "  wrote fixture %s\n", saved)
				}
				if saveErr != nil {
					fmt.Fprintf(out, "  FIXTURE NOT WRITTEN: %v\n", saveErr)
					unsaved = append(unsaved, n)
				}
				reports = append(reports, rep)
				mu.Unlock()
			}
		}(checkers[w], targets[lo:hi])
	}
	wg.Wait()

	sort.Slice(reports, func(i, j int) bool { return reports[i].Number < reports[j].Number })
	var mismatched, unchecked []uint64
	for _, r := range reports {
		switch r.Verdict {
		case replay.VerdictMismatch:
			mismatched = append(mismatched, r.Number)
		case replay.VerdictUnchecked:
			unchecked = append(unchecked, r.Number)
		}
	}
	calls := src.Calls()
	elapsed := time.Since(start)
	fmt.Fprintf(out, "\n%d block(s) in %s, %d RPC round trips (%.1f per block)\n",
		len(reports), elapsed.Round(time.Millisecond), calls, float64(calls)/float64(len(reports)))
	if len(unchecked) > 0 {
		fmt.Fprintf(out, "could not check %d block(s): %s\n", len(unchecked), ranges(unchecked))
	}
	if len(unsaved) > 0 {
		sort.Slice(unsaved, func(i, j int) bool { return unsaved[i] < unsaved[j] })
		fmt.Fprintf(out, "could not write the fixture of %d block(s): %s\n", len(unsaved), ranges(unsaved))
	}
	switch {
	case len(mismatched) > 0:
		fmt.Fprintf(out, "MISMATCH: this build would not reproduce %d block(s): %s\n", len(mismatched), ranges(mismatched))
		return exitMismatch
	case len(unchecked) > 0:
		fmt.Fprintf(out, "no mismatch, but %d block(s) unchecked\n", len(unchecked))
		return exitUnchecked
	case len(unsaved) > 0:
		// The blocks match, but what was asked for was not produced; not a pass.
		fmt.Fprintf(out, "no mismatch, but %d fixture(s) not written\n", len(unsaved))
		return exitUnchecked
	default:
		fmt.Fprintf(out, "OK: this build reproduces all %d block(s) exactly\n", len(reports))
		return exitMatch
	}
}

// fullTargets collects the blocks to check. --block keeps its 10,000-block cap;
// --from/--to is uncapped here, since --full is the mode meant for long sweeps,
// and is sampled with --every. With --upgrades/--governance, --from/--to keep
// their meaning of bounding the log sweep.
func fullTargets(ctx context.Context, client *rpc.Client, opts options, head uint64) ([]uint64, error) {
	set := map[uint64]bool{}
	for _, n := range opts.blocks {
		set[n] = true
	}
	if opts.upgrades || opts.governance {
		if opts.upgrades {
			found, err := sweep(ctx, client, systemcontract.RuntimeUpgradeContractAddress, runtimeUpgradeTopic, opts, head, true)
			if err != nil {
				return nil, fmt.Errorf("enumerate runtime upgrades: %w", err)
			}
			for n := range found {
				set[n] = true
			}
		}
		if opts.governance {
			found, err := sweep(ctx, client, systemcontract.GovernanceContractAddress, governanceExecutedTopic, opts, head, false)
			if err != nil {
				return nil, fmt.Errorf("enumerate governance executions: %w", err)
			}
			for n := range found {
				set[n] = true
			}
		}
	} else if opts.from != 0 || opts.to != 0 {
		to := opts.to
		if to == 0 || to > head {
			to = head
		}
		if opts.from > to {
			return nil, fmt.Errorf("--from %d is after --to %d", opts.from, to)
		}
		every := max(opts.every, 1)
		for n := max(opts.from, 1); n <= to; n += every {
			set[n] = true
		}
	}
	out := make([]uint64, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// ranges prints a sorted block list compactly: 1-3, 7, 9-12.
func ranges(blocks []uint64) string {
	var out string
	for i := 0; i < len(blocks); {
		j := i
		for j+1 < len(blocks) && blocks[j+1] == blocks[j]+1 {
			j++
		}
		if out != "" {
			out += ", "
		}
		if i == j {
			out += fmt.Sprint(blocks[i])
		} else {
			out += fmt.Sprintf("%d-%d", blocks[i], blocks[j])
		}
		i = j + 1
	}
	return out
}
