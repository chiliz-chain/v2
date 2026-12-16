package replay

import (
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus/parlia"
	"github.com/ethereum/go-ethereum/core/types"
)

// Verdict is the outcome of checking one block.
type Verdict int

const (
	// VerdictMatch: this build reproduces the block exactly.
	VerdictMatch Verdict = iota
	// VerdictMismatch: this build would reject the block or produce a different one.
	VerdictMismatch
	// VerdictUnchecked: some check could not run (data unavailable or failed
	// verification). Says nothing either way about this build.
	VerdictUnchecked
)

func (v Verdict) String() string {
	switch v {
	case VerdictMatch:
		return "match"
	case VerdictMismatch:
		return "mismatch"
	default:
		return "could not check"
	}
}

// Diff is one difference between the chain and this build.
//
// Kind is a stable dotted identifier (fixtures pin on it): header, process,
// systx, systx.<field>, tx.count, tx.hash, tx.status, tx.gasUsed, tx.logs,
// block.gasUsed, block.bloom, block.receiptsRoot, block.requests, block.stateRoot,
// account.exists, account.balance, account.nonce, account.codeHash, storage.
//
// Chain and Ours are the raw values (decimal or hex). The unexported fields carry
// what the report needs to present a difference readably; they never change what
// the difference is.
type Diff struct {
	Kind  string
	Where string
	Chain string
	Ours  string

	sys  *sysTxPair // on the leading "systx" diff: both calls, decoded
	word *wordDiff  // on "tx.logs": the one 32-byte word that differs, when it is one
}

// sysTxPair is a system transaction on both sides, decoded for the report.
type sysTxPair struct{ chain, ours *sysCall }

type sysCall struct {
	to      *common.Address
	method  string // "" for a plain transfer
	decoded bool
	args    []parlia.SystemCallArg
}

// name is the method, "transfer", or "undecoded call".
func (c *sysCall) name() string {
	switch {
	case !c.decoded:
		return "undecoded call"
	case c.method == "":
		return "transfer"
	}
	return c.method
}

// wordDiff is one differing 32-byte word of a log (a topic or a data word).
type wordDiff struct {
	What        string // "log 0, data word 1"
	Chain, Ours common.Hash
	More        int // further differing words in the same log
}

func (d Diff) String() string {
	switch {
	case d.Chain == "" && d.Ours == "":
		return fmt.Sprintf("%s: %s", d.Kind, d.Where)
	case d.Where == "":
		return fmt.Sprintf("%s: chain %s, this build %s", d.Kind, d.Chain, d.Ours)
	default:
		return fmt.Sprintf("%s %s: chain %s, this build %s", d.Kind, d.Where, d.Chain, d.Ours)
	}
}

// BlockReport is everything found about one block.
type BlockReport struct {
	Number   uint64
	Hash     common.Hash
	Coinbase common.Address
	Txs      int
	Verdict  Verdict
	Reason   string // why the block could not be checked

	Diffs []Diff
	// Info is the informational second pass after Finalize rejected the block:
	// what this build would have produced instead. Never part of the verdict.
	Info  []Diff
	Notes []string

	Elapsed time.Duration
}

// DiffKinds lists the distinct kinds found, in first-seen order.
func (r *BlockReport) DiffKinds() []string {
	var (
		seen = map[string]bool{}
		out  []string
	)
	for _, d := range r.Diffs {
		if !seen[d.Kind] {
			seen[d.Kind] = true
			out = append(out, d.Kind)
		}
	}
	return out
}

func short(h common.Hash) string {
	s := h.Hex()
	return s[:10] + "…"
}

// systemTxDiffs describes two system transactions side by side, decoding the call
// with the ABI this build packs it with. It compares the fields Parlia's signer
// hash covers; fields that agree are left out, and the leading "systx" line names
// the transaction either way.
func systemTxDiffs(engine *parlia.Parlia, where string, chain, ours *types.Transaction) []Diff {
	c, o := decodeSysCall(engine, chain), decodeSysCall(engine, ours)
	out := []Diff{{Kind: "systx", Where: where, Chain: txSummary(chain, c), Ours: txSummary(ours, o),
		sys: &sysTxPair{chain: c, ours: o}}}
	if chain == nil || ours == nil {
		return out
	}
	add := func(field, cv, ov string) {
		if cv != ov {
			out = append(out, Diff{Kind: "systx." + field, Where: where, Chain: cv, Ours: ov})
		}
	}
	add("to", addrOf(chain.To()), addrOf(ours.To()))
	add("nonce", fmt.Sprint(chain.Nonce()), fmt.Sprint(ours.Nonce()))
	add("value", chain.Value().String(), ours.Value().String())
	add("gas", fmt.Sprint(chain.Gas()), fmt.Sprint(ours.Gas()))
	add("gasPrice", chain.GasPrice().String(), ours.GasPrice().String())
	if !c.decoded || !o.decoded || c.method != o.method || len(c.args) != len(o.args) {
		add("data", hexutil.Encode(chain.Data()), hexutil.Encode(ours.Data()))
		return out
	}
	for i := range c.args {
		add(c.method+"."+c.args[i].Name, formatArg(c.args[i].Value), formatArg(o.args[i].Value))
	}
	return out
}

func decodeSysCall(engine *parlia.Parlia, tx *types.Transaction) *sysCall {
	if tx == nil {
		return nil
	}
	method, args, ok := engine.DecodeSystemCall(toOf(tx), tx.Data())
	return &sysCall{to: tx.To(), method: method, decoded: ok, args: args}
}

func txSummary(tx *types.Transaction, c *sysCall) string {
	if tx == nil {
		return "(none)"
	}
	call := hexutil.Encode(tx.Data())
	if c.decoded {
		parts := make([]string, len(c.args))
		for i, a := range c.args {
			parts[i] = fmt.Sprintf("%s=%s", a.Name, formatArg(a.Value))
		}
		call = fmt.Sprintf("%s(%s)", c.method, strings.Join(parts, ", "))
		if c.method == "" {
			call = c.name()
		}
	}
	return fmt.Sprintf("[to %s value %s %s]", addrOf(tx.To()), tx.Value(), call)
}

func formatArg(v interface{}) string {
	switch v := v.(type) {
	case *big.Int:
		return v.String()
	case common.Address:
		return v.Hex()
	case []byte:
		return hexutil.Encode(v)
	default:
		return fmt.Sprint(v)
	}
}

func addrOf(a *common.Address) string {
	if a == nil {
		return "(creation)"
	}
	return a.Hex()
}

func toOf(tx *types.Transaction) common.Address {
	if tx.To() == nil {
		return common.Address{}
	}
	return *tx.To()
}
