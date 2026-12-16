---
applyTo: "eth/tracers/**,eth/state_accessor.go,core/state_transition.go,core/types/transaction.go,internal/replay/**,cmd/replaycheck/**"
---

# Reviewing transaction replay and tracing

Chiliz mints CHZ in places upstream does not: the Tokenomics deposit (Dragon8, every block), and
the one-time Pepper8 and Pipe8 mints. Anywhere state is re-executed **outside** consensus, those
credits have to be mirrored or traces and state diverge from the chain.

## The mirroring rule

Existing sites, all of which check `IsTokenomicsDeposit()` / `IsPepper8Deposit()` /
`IsPipe8Deposit()` after system transactions and credit the coinbase:

- `eth/tracers/api.go`
- `eth/state_accessor.go`
- `eth/tracers/native/prestate.go` and `eth/tracers/js/internal/tracers/prestate_tracer.js`

**If a PR adds a new code path that replays transactions — a new tracer API, a simulation
endpoint, an `eth_simulateV1`-style feature, a new state-reconstruction helper — the deposit
handling must be added there too.** This is the most likely way an upstream feature breaks Chiliz
silently: it merges cleanly, it is correct for BSC, and it reports wrong balances here. Flag a new
replay path that does not handle the deposits.

Upstream changes to tracer internals that do *not* touch these blocks are fine to take as-is.

## Fee validation

`core/state_transition.go` exempts zero-gas-price system transactions and Pepper8/Pipe8 deposits
from the coinbase from the `GasFeeCap >= BaseFee` check, and clamps the effective tip at 0 to avoid
negative-tip arithmetic. Flag any tightening of these exemptions, and flag a switch of the
system-transaction detection predicate (for example to an `EffectiveGasPriceForBSC()`-based check)
that is not fork-gated — it retroactively changes which historical transactions counted as system
transactions.

`core/types/transaction.go` carries the public `EffectiveGasPrice()` helper (and
`EffectiveGasPriceForBSC()`) that this detection path depends on — a Chiliz export, not upstream's.

## Replay fixtures

`internal/replay/TestReplayFixtures` re-executes real historical mainnet and spicy transactions
offline against their captured pre-state and pins the gas the chain actually charged. It is the
tripwire for any un-fork-gated change that alters gas retroactively — the COR-193 class, where a
resync stops dead at a block the fleet already produced.

**A diff that edits expected values in `internal/replay/testdata` is a finding, not a fix.** Those
numbers are chain history. If the fixture fails, the change altered replay semantics; the change
is what needs fixing. Adding *new* fixtures is fine.

`internal/replay/TestFullBlockFixtures` does the same for **whole blocks** (`testdata/full/*.json.gz`,
captured by `replaycheck --full --save-fixture`): header checks, `Process`, Parlia's `Finalize`,
receipts, state root and every touched account. It catches what gas-only replay cannot — a system
transaction this build generates differently (COR-172/COR-257: a wrong Tokenomics deposit matches
on gas and is still rejected by `Finalize`). A fixture's `expect`/`expectDiffs` flip only in the PR
that fixes that block, and the PR should say so; flipping one anywhere else is the same finding as
retuning a gas fixture.

`internal/replay` and `cmd/replaycheck` must never trust an RPC answer beyond the endpoint's header
chain: every value is checked against a hash this build computes (block hash, header links,
`eth_getProof` against the state root, receipt root, code hash), and a field the covering root does
not commit to (e.g. a receipt's `gasUsed` or `transactionHash`) is derived, not read. The header
chain itself is trusted — only block 0 is compared with this build's genesis — so a coherent
non-canonical endpoint gets a verdict about its own chain. A change that uses a field of an RPC
answer without such a check, reads a header outside `ensureHeaders`, or that turns a failed check
into a verdict instead of "could not check", is a finding.
