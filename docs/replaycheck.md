# replaycheck — checking that a build can still replay old blocks

## What this is for

Some code changes accidentally change how much gas an old transaction costs. When that
happens, the client can no longer re-execute blocks that are already on the chain, so a
fresh archive sync stops dead at that block and never gets past it. That is what happened
in COR-193.

`replaycheck` catches this before a resync does. You give it a block number, it downloads
that block's history from any RPC endpoint, and then it re-runs every transaction in the
block **using the code you have checked out right now**. If your build charges different
gas than the chain charged, it tells you and exits with an error.

The RPC endpoint is only used to fetch history. It is never asked whether the numbers are
correct — that comes from your local build. This matters: it means you can test a fix
before deploying it anywhere.

## Before you start

You need:

- Go installed (the repo's normal build requirements).
- An RPC endpoint with the `debug` namespace enabled and enough history to reach the block
  you care about. The public ones work: `https://rpc.chiliz.com` (mainnet, the default) and
  `https://spicy-rpc.chiliz.com` (Spicy).

## Step 1 — build it

```
make replaycheck
```

This puts the binary at `./build/bin/replaycheck`. You can also skip the build and use
`go run ./cmd/replaycheck` instead — every example below works either way.

## Step 2 — check a single block

```
./build/bin/replaycheck --block 31384697
```

It prints one line per block and finishes with a verdict. If everything lines up:

```
block 31384697 (requested), 3 tx, baseFee 2500000000000
  match

OK: this build replays all 1 block(s) exactly
```

If your build disagrees with the chain, you get the transaction, both numbers and the
difference:

```
block 31384697 (requested), 3 tx, baseFee 2500000000000
  tx 0 0x82de9da7…: canonical 1450973, this build 1453473 (+2500)
  fee pool from this build's gas 2906946000000000 != system-transaction payout 2901946000000000 (+5000000000000) -> this build cannot import this block

error: this build diverges on 1 of 1 block(s): [31384697]
```

Read it like this:

- **canonical** — what the chain actually charged, from the receipt.
- **this build** — what your checked-out code charges now.
- **+2500** — how far off you are. Anything other than zero is a problem.
- The **fee pool** line is the important one. Every block ends with system transactions
  that pay out the block's fees, and the amount is derived from gas used. If your gas is
  wrong, that payout no longer adds up, and that is exactly the error an importing node
  raises. When you see "cannot import this block", a resync would stop there.

On blocks with no fees to pay out you will see `no deposit() system transaction in this
block` instead of a fee-pool line. That is normal, not a warning — there was nothing to
cross-check. The per-transaction gas comparison still ran.

The command exits `0` when everything matches and non-zero when it does not, so you can use
it in CI or as a `git bisect` predicate.

## Step 3 — check more than one block

A range (inclusive, up to 10,000 blocks):

```
./build/bin/replaycheck --block 31000000-31000010
```

Several blocks or ranges at once — repeat the flag:

```
./build/bin/replaycheck --block 31384697 --block 16993611
```

Every system-contract runtime upgrade the network has ever done:

```
./build/bin/replaycheck --upgrades
```

Every governance proposal that was executed:

```
./build/bin/replaycheck --governance
```

These two are the useful ones after a BSC upstream merge. They find the interesting blocks
themselves by scanning logs, so you do not need to know which blocks to look at. A full
mainnet sweep is around 50 blocks and takes a few minutes.

## Step 4 — check Spicy instead of mainnet

Point `--rpc` at the other endpoint. Everything else is the same:

```
./build/bin/replaycheck --rpc https://spicy-rpc.chiliz.com --upgrades
```

The tool reads the chain ID from the endpoint and picks the matching fork schedule from
`config/embedded/`, so you do not have to tell it which network you are on.

## Step 5 — see what the deployed nodes think too

Add `--remote-trace`:

```
./build/bin/replaycheck --block 31384697 --remote-trace -v
```

Now each line shows a third number: what the endpoint's own node charges. This is how you
tell two different situations apart:

| Your build | The endpoint | What it means |
|---|---|---|
| matches | matches | Nothing wrong. |
| matches | wrong | Your fix works, the deployed nodes still need upgrading. |
| wrong | matches | You broke something the deployed nodes get right. |
| wrong | wrong | A real bug that is live in production. |

`-v` prints every transaction rather than only the failing ones. Useful when you want to
see the numbers rather than just a pass or fail.

## Step 6 — turn a block into a permanent test

If you find a block worth guarding forever, save it as a fixture:

```
./build/bin/replaycheck --block 31384697 --save-fixture internal/replay/testdata
```

That writes one JSON file per transaction containing the transaction, the state it read and
the gas the chain charged. Commit those files. From then on:

```
go test ./internal/replay/
```

replays them offline — no network, no endpoint, no chain state — and fails if any future
change moves the gas. Adding a fixture needs no code changes; the test picks up whatever is
in the directory. Open the file and fill in the `comment` field to say why the block is
there, so whoever hits the failure later knows what it is protecting.

This offline test is part of the smoke set to run after any upstream merge:

```
go test ./consensus/parlia/... ./core/vm/... ./params/... ./internal/replay/...
```

## Step 7 — replay whole blocks (`--full`)

Everything above compares **gas**, one transaction at a time. That cannot see anything Parlia
decides at the end of a block, in `Finalize`: the system transactions this build generates and
checks against the block's own (the Tokenomics deposit, slashes, Pepper8/Pipe8 mints), the
validator list on epoch blocks, the Snake8Fix frequency check, and the final state. COR-172 was
that kind of problem: every transaction's gas matched, and import still rejected the block.

`--full` re-runs each block the way an importing node does, with the code you have checked out
and the fork schedule compiled into it:

1. the header checks import runs (`VerifyHeader`),
2. every transaction and then Parlia's `Finalize`, through the real `StateProcessor`,
3. the comparisons import makes afterwards: gas used, logs bloom, receipts root, state root,

and then it lists **every** difference instead of stopping at the first:

```
./build/bin/replaycheck --rpc https://spicy-rpc.chiliz.com --full --block 14670000-14670500 --workers 4
```

A matching block prints `block N 0x…, K tx — match`. A block this build would reject looks like
this (spicy 14,670,010 on a build from before the COR-257 fix, which applied the Dragon8Fix table
422 blocks early):

```
block 14670010 0xe8b4c962…, 1 tx — MISMATCH
  Finalize rejects the block: the Tokenomics deposit (system tx to 0x…7006) is not the one this build generates.

  system tx: deposit() → 0x…7006 Tokenomics, validatorAddress 0x4dD7…B9d9 coinbase (same on both sides)
                    chain                                 this build            difference
    value           73.494713005506851787 CHZ             74.3794963191288 CHZ  +0.884783313621948213 CHZ (+1.20%)
    newTotalSupply  8,966,962,252.287122347358109223 CHZ  8,888,888,888 CHZ     -78,073,364.287122347358109223 CHZ (-0.87%)
    inflationPct    8615809989040588800                   87961192355797800     ×0.0102

  if this build had produced the block (informational, not part of the verdict):
    receipts
      tx 0 0x2d0097cf…  log 0, data word 1: 51446299391174006063 → 51755973550941687938 (+309674159767681875)
    balances
                             chain                              this build                         difference
      0x…1000 validator set  50,476,865.311122657188568491 CHZ  50,476,865.88623181104283483 CHZ   +0.575109153854266339 CHZ (+0.0000011%)
      0x…7006 Tokenomics     1,003,124 wei                      1,003,123 wei                      -1 wei (-0.000100%)
      …
    storage
                             slot         chain → this build
      0x…1000 validator set  0xef85…05a8  0x07d0000000000000000000000002d358f0e3ce7f0000076f[79d469e84db00027 → 81cf9ca2c43f1c0a]  (high 24 bytes equal)
      0x…7006 Tokenomics     0x66         8966962252287122347358109223 → 8888888888000000000000000000 (-78073364287122347358109223)
      …
```

Read it like this:

- The **first line under the block** says what failed in plain words: a system transaction
  `Finalize` rejects, a transaction that fails to execute (`Execution fails: …`), a header check
  (`Header check fails: …`), or else how many differences were found and where.
- A **system transaction** that does not match is decoded with the ABI this build packs it with:
  one line names the call, its target and the arguments that agree; then a row per field that
  differs. Import stops at that point, so the verdict does too.
- **Amounts** are exact: tx values, balances and the arguments known to be wei (`newTotalSupply`)
  are shown in CHZ with every significant decimal, or in wei below one gwei, with the signed
  difference and the change in percent. Numbers whose scale the tool does not know
  (`inflationPct`) stay raw, with the ratio this build / chain.
- **Addresses** are shortened (`0x…7006`, `0x4dD7…B9d9`) and labelled when they are system
  contracts, the Pepper8/Pipe8 recipient or the block's coinbase.
- **Storage values and log words** are shown in decimal when both sides fit in 128 bits (this is
  how the total supply in Tokenomics slot `0x66` reads); otherwise in hex, with the high bytes both
  sides share written once and the differing tail in brackets. A log difference names the 32-byte
  data word (or topic) that differs.
- **If this build had produced the block** is a second, informational pass: the user transactions,
  then the system transactions this build generates itself, compared account by account with the
  chain. It shows where a wrong deposit leaves the state, leaves out what the verdict section
  already shows, and is never part of the verdict.
- For a block that executes, differences are grouped into receipts (status, gas used, logs), block
  totals (gas used, bloom, receipts root, state root), balances, accounts (nonce, code, existence)
  and storage.
- `-v` also prints every difference in its raw form, one per line with its kind id (`systx.value`,
  `account.balance`, `storage`, …) and full values — the ids whole-block fixtures pin, and the form
  to grep.
- **could not check: …** means some data could not be fetched or did not verify. It says nothing
  about this build either way.

With COR-257 fixed, blocks 14,670,010–14,670,431 run the legacy Dragon8 formula as the chain did.
That formula uses floating point whose result depends on the CPU, so since COR-317 import takes the
block's `inflationPct` when it is within 4 float steps (4,096) of this build's. On the float paths
that have been measured (arm64, and amd64 with and without FMA) the whole legacy window
(13,614,088–14,670,431) matches, and `TestDragon8LegacyWholeWindow` checks that block by block. A
legacy block that still shows an `inflationPct` difference was rejected for being outside that
tolerance, which means one of two things: the block is wrong, or this build runs a float path
nobody has measured (`GOAMD64=v3`, ppc64le, s390x, riscv64, or a Go release that changed
`math.Exp`/`math.Pow`). Run `TestDragon8LegacyWholeWindow` on that build; if it fails, report it
with both values rather than treating the block as bad. A schedule bug instead shows a Dragon8Fix table value on one side, like `87961192355797800` in the
`inflationPct` row of the example above. 14,670,432, the first Dragon8Fix
block, and every block after it are integer-only and match everywhere.

### Exit codes

| Code | Meaning |
|---|---|
| 0 | every block matches |
| 1 | at least one block mismatches |
| 2 | nothing mismatched, but at least one block could not be checked, or a `--save-fixture` fixture could not be written |

For `git bisect run`, map 2 to 125 so an unreachable endpoint skips a commit instead of blaming it.
The range below is the last year-0 and first year-1 block of the Dragon8Fix table, so it fails if
`dragon8FixTime` moves in either direction; 14,670,432 would match on every schedule variant.

```
cat > /tmp/bisect-full.sh <<'SH'
#!/bin/sh
go run ./cmd/replaycheck --rpc https://spicy-rpc.chiliz.com --full --block 25167795-25167796
case $? in 0) exit 0 ;; 1) exit 1 ;; *) exit 125 ;; esac
SH
chmod +x /tmp/bisect-full.sh && git bisect run /tmp/bisect-full.sh
```

### What the endpoint must serve

`eth_getProof` for historical blocks, `debug_getRawBlock`, `eth_getHeaderByNumber`,
`eth_getBlockReceipts` and `eth_getCode`. `debug_traceBlockByNumber` with the `prestateTracer` is
optional: it only helps batch the proof requests and widens the post-state comparison. The
`parlia` namespace, `debug_dbGet` and `debug_executionWitness` are **not** needed. The public
`https://spicy-rpc.chiliz.com` and `https://rpc.chiliz.com` both work. Before checking anything,
`--full` confirms the endpoint's block 0 is this build's genesis and that it answers `eth_getProof`
for the first requested block.

### What is checked, and the one thing that is trusted

The endpoint is a source of history only, and every answer is checked for consistency against its
header chain. The raw block must hash to the header at its height; every header below it must hash
to its child's `parentHash`; every account and storage value comes from an `eth_getProof` answer
checked against the parent's (or the block's) state root; code must hash to the account's code
hash; the chain's receipts must hash to the header's receipts root. Receipt fields that root does
not cover are not read from the answer: transaction hashes come from the verified block and
per-transaction gas from the cumulative gas. An answer that fails any of those makes the block
**could not check**, never a pass and never a mismatch.

What is **not** checked is that the header chain itself is canonical. Only block 0 is compared with
this build's genesis; the headers above it are checked against each other, not against a checkpoint
or the validators' signatures back to genesis. An endpoint that serves a coherent but non-canonical
chain therefore gets a definite verdict — about *that* chain. When a verdict matters, cross-check the
block hash in the report against a second endpoint or an explorer.

Parlia's own contract reads during `Finalize` (Tokenomics supply, validator set, stakes) run
locally with this build against the same proven parent state; they are not forwarded to the
endpoint. If one of them cannot be served, the block is "could not check" — this matters because
the Snake8Fix frequency check fails open on a stake-read error and would otherwise pass silently.

The validator snapshot is derived locally too: the tool plants a snapshot just after the last
validator-set switch far enough back, from the epoch header's validator list, and Parlia's own
snapshot code walks every header from there up to the block, as import does. The epoch header and
the one before it (whose validator count sizes the plant) are link-checked like every other header,
so the first block of a run fetches up to two epochs of headers (14,400 on spicy, 57,600 on
mainnet); later blocks of the same run reuse them.

The state root is recomputed from the proof nodes plus this build's changes. A deletion can need a
trie node no proof contained; then the root is reported as not computable and the per-account
comparison decides.

### Ranges, sampling and speed

`--block N-M` keeps its 10,000-block cap. For longer sweeps use `--from`/`--to`, which in `--full`
mode is uncapped, and `--every K` to check every K-th block. `--workers N` checks N blocks at a time,
each worker with its own Parlia engine (a shared one would let blocks influence each other through
cached snapshots, COR-174). `--upgrades` and `--governance` work with `--full` too.

Measured against the public spicy endpoint: 14,670,000–14,670,500 (501 blocks) took just under two
minutes with 4 workers, about 7 RPC round trips per block after the first. Mostly-empty blocks are
the cheap case; a busy block costs one batched proof request per ~25 touched accounts.

### Offline fixtures

```
./build/bin/replaycheck --rpc https://spicy-rpc.chiliz.com --full --block 14670432 --save-fixture /tmp/fixtures
```

writes `/tmp/fixtures/spicy_14670432.json.gz` with everything the check read: the raw block, the 256
headers below it, every proof and code blob, the chain's receipts, and the verdict it reached. (Save
to a scratch directory: that block already has a committed fixture, and saving straight into
`internal/replay/testdata/full` would overwrite it.) For a new block, copy the file into
`internal/replay/testdata/full`, fill in its `comment` and commit it; `TestFullBlockFixtures` then replays it offline in `go test` through the
same verification as a live endpoint. The one difference: instead of an epoch of headers, the fixture
carries the Parlia snapshot at the parent, exported by this code at capture time, so an offline
replay does not re-derive the snapshot. A fixture pins its verdict and the kinds of difference found;
as with the gas fixtures, those only change in the PR that fixes the block.

## Things worth knowing

- **A failing fixture test is a real signal, not a flaky one.** If `TestReplayFixtures`
  starts failing after a merge, some change altered gas for blocks already on the chain.
  Find the change. Do not adjust the expected number in the fixture.
- **This does not replace a resync.** It checks the blocks you point it at. Only a full
  sync from genesis proves that no *other* block diverges.
- **System transactions have one caveat.** The tool also replays the block's own system
  transactions (the `deposit()` calls at the end of each block). Their starting state is
  captured from the endpoint's tracer, which sets the coinbase balance up slightly
  differently than block production does. In practice these match, but if one of them
  reports a difference, rule that out before believing it. A normal user transaction has no
  such caveat.
- **Speed.** Each transaction needs two or three RPC calls, so expect a few seconds per
  block against a public endpoint. Transient network failures are retried automatically, and
  a block that cannot be fetched is reported as unchecked rather than killing the whole run.

## All the options

```
--rpc URL              endpoint to fetch history from (default https://rpc.chiliz.com)
--block N | N-M        block or inclusive range to check; repeatable
--upgrades             check every system-contract runtime upgrade on the network
--governance           check every executed governance proposal on the network
--from N / --to N      limit the block range that --upgrades and --governance scan
--chunk N              log-scan chunk size for those sweeps (default 4,000,000)
--genesis NAME         force chiliz, spicy or scoville instead of using the chain ID
--save-fixture DIR     write a replay fixture per transaction into DIR
--remote-trace         also report the gas the endpoint itself charges
-v                     print every transaction, not just the failing ones

--full                 replay whole blocks as import does (see Step 7)
--workers N            --full: blocks checked in parallel (default 1)
--every K              --full: check every K-th block of the --from/--to range
--from N / --to N      --full without --upgrades/--governance: the (uncapped) range to check
--save-fixture DIR     --full: write a whole-block fixture per block into DIR
```
