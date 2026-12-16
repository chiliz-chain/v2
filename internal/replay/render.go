package replay

// The human-readable form of a BlockReport. Presentation only: what a Diff is,
// the verdict and DiffKinds() are decided in block.go; this file groups the
// differences, names the addresses, shows wei as exact CHZ and 32-byte words as
// numbers when they are small enough to be one. With -v the raw Diff.String()
// lines follow, which is the grep-able form fixtures pin kinds on.

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"math/big"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/pepper8"
	"github.com/ethereum/go-ethereum/common/pipe8"
	"github.com/ethereum/go-ethereum/common/systemcontract"
	"github.com/ethereum/go-ethereum/params"
)

// Format prints the report the way replaycheck shows it.
func (r *BlockReport) Format(w io.Writer, verbose bool) {
	fmt.Fprintf(w, "block %d %s, %d tx", r.Number, short(r.Hash), r.Txs)
	if verbose && r.Elapsed > 0 {
		fmt.Fprintf(w, ", %s", r.Elapsed.Round(time.Millisecond))
	}
	switch r.Verdict {
	case VerdictMatch:
		fmt.Fprintln(w, " — match")
	case VerdictMismatch:
		fmt.Fprintln(w, " — MISMATCH")
	default:
		fmt.Fprintln(w, " — could not check")
		fmt.Fprintf(w, "  could not check: %s\n", r.Reason)
	}
	body := r.Diffs
	if r.Verdict == VerdictMismatch && len(r.Diffs) > 0 {
		line, covers := r.headline()
		fmt.Fprintf(w, "  %s\n", line)
		if covers {
			body = body[1:]
		}
	}
	if len(body) > 0 {
		fmt.Fprintln(w)
		r.renderDiffs(w, "  ", body)
	}
	if r.Verdict == VerdictUnchecked && len(r.Diffs) > 0 {
		fmt.Fprintln(w, "  (differences above were found before the check stopped; they are not a verdict)")
	}
	if info := r.infoOnly(); len(info) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "  if this build had produced the block (informational, not part of the verdict):")
		r.renderDiffs(w, "    ", info)
	}
	for _, n := range r.Notes {
		fmt.Fprintf(w, "  note: %s\n", n)
	}
	if verbose && len(r.Diffs)+len(r.Info) > 0 {
		fmt.Fprintln(w, "  raw:")
		for _, d := range r.Diffs {
			fmt.Fprintf(w, "    %s\n", d)
		}
		for _, d := range r.Info {
			fmt.Fprintf(w, "    info: %s\n", d)
		}
	}
}

// headline is one plain sentence saying what failed, from the first difference.
// It also reports whether it fully states that difference (header, process), in
// which case the body leaves it out.
func (r *BlockReport) headline() (string, bool) {
	d := r.Diffs[0]
	switch d.Kind {
	case "systx":
		return "Finalize rejects the block: " + sysTxSentence(d, r.Coinbase) + ".", false
	case "process":
		return "Execution fails: " + d.Where, true
	case "header":
		return "Header check fails: " + d.Where, true
	}
	counts := map[string]int{}
	for _, d := range r.Diffs {
		counts[category(d.Kind)]++
	}
	var parts []string
	for _, c := range []string{"system transactions", "transactions", "block totals", "state", "other"} {
		if counts[c] > 0 {
			parts = append(parts, fmt.Sprintf("%d in %s", counts[c], c))
		}
	}
	return fmt.Sprintf("%d difference%s (%s).", len(r.Diffs), plural(len(r.Diffs)), strings.Join(parts, ", ")), false
}

func sysTxSentence(d Diff, coinbase common.Address) string {
	if d.sys == nil {
		return "a system transaction differs"
	}
	c, o := d.sys.chain, d.sys.ours
	switch {
	case c == nil && o == nil:
		return "a system transaction differs"
	case c == nil:
		return fmt.Sprintf("this build generates a system tx (%s) that the block does not carry", callName(o, coinbase))
	case o == nil:
		return fmt.Sprintf("the block carries a system tx (%s) that this build does not generate", callName(c, coinbase))
	}
	to := ""
	if c.to != nil {
		to = shortAddr(*c.to)
		if l := label(*c.to, coinbase); l != "" && c.method != "" {
			return fmt.Sprintf("the %s %s (system tx to %s) is not the one this build generates", l, c.method, to)
		}
	}
	return fmt.Sprintf("the system tx %s is not the one this build generates", callName(c, coinbase))
}

func callName(c *sysCall, coinbase common.Address) string {
	m := c.name()
	if c.to == nil {
		return m + " (creation)"
	}
	return m + " to " + addrLabel(*c.to, coinbase)
}

// category groups kinds for the headline count.
func category(kind string) string {
	switch {
	case isSysTx(kind):
		return "system transactions"
	case strings.HasPrefix(kind, "tx."):
		return "transactions"
	case strings.HasPrefix(kind, "block."):
		return "block totals"
	case strings.HasPrefix(kind, "account.") || kind == "storage":
		return "state"
	default:
		return "other"
	}
}

func isSysTx(kind string) bool { return kind == "systx" || strings.HasPrefix(kind, "systx.") }

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// infoOnly is Info without what the verdict section already shows: the second
// pass regenerates the same rejected system tx (under a "system tx N" Where) and
// the same receipts.
func (r *BlockReport) infoOnly() []Diff {
	key := func(d Diff) string {
		if isSysTx(d.Kind) {
			return d.Kind + "\x00" + d.Chain + "\x00" + d.Ours
		}
		return d.Kind + "\x00" + d.Where + "\x00" + d.Chain + "\x00" + d.Ours
	}
	seen := map[string]bool{}
	for _, d := range r.Diffs {
		seen[key(d)] = true
	}
	var out []Diff
	for _, d := range r.Info {
		if !seen[key(d)] {
			out = append(out, d)
		}
	}
	return out
}

// renderDiffs prints diffs grouped by what they are about.
func (r *BlockReport) renderDiffs(w io.Writer, ind string, diffs []Diff) {
	var (
		receipts, totals, balances, accounts, storage, other []Diff
		sys                                                  [][]Diff
	)
	for _, d := range diffs {
		switch {
		case d.Kind == "systx":
			sys = append(sys, []Diff{d})
		case isSysTx(d.Kind):
			if n := len(sys); n > 0 && sys[n-1][0].Where == d.Where {
				sys[n-1] = append(sys[n-1], d)
			} else {
				sys = append(sys, []Diff{d}) // no leading line: the call was deduplicated
			}
		case strings.HasPrefix(d.Kind, "tx."):
			receipts = append(receipts, d)
		case strings.HasPrefix(d.Kind, "block."):
			totals = append(totals, d)
		case d.Kind == "account.balance":
			balances = append(balances, d)
		case strings.HasPrefix(d.Kind, "account."):
			accounts = append(accounts, d)
		case d.Kind == "storage":
			storage = append(storage, d)
		default:
			other = append(other, d)
		}
	}
	for _, d := range other {
		switch d.Kind {
		case "info":
			fmt.Fprintf(w, "%s%s\n", ind, d.Where)
		case "header":
			fmt.Fprintf(w, "%sheader check fails: %s\n", ind, d.Where)
		case "process":
			fmt.Fprintf(w, "%sexecution fails: %s\n", ind, d.Where)
		default:
			fmt.Fprintf(w, "%s%s\n", ind, d)
		}
	}
	for _, g := range sys {
		r.renderSysTx(w, ind, g)
	}
	if len(receipts) > 0 {
		fmt.Fprintf(w, "%sreceipts\n", ind)
		for _, d := range receipts {
			fmt.Fprintf(w, "%s  %s\n", ind, receiptLine(d))
		}
	}
	if len(totals) > 0 {
		fmt.Fprintf(w, "%sblock totals\n", ind)
		for _, d := range totals {
			fmt.Fprintf(w, "%s  %s\n", ind, totalsLine(d))
		}
	}
	if len(balances) > 0 {
		fmt.Fprintf(w, "%sbalances\n", ind)
		rows := [][]string{{"", "chain", "this build", "difference"}}
		for _, d := range balances {
			c, o := parseInt(d.Chain), parseInt(d.Ours)
			row := []string{r.labelAddr(d.Where), d.Chain, d.Ours, ""}
			if c != nil && o != nil {
				row[1], row[2], row[3] = formatWei(c), formatWei(o), weiDelta(c, o)
			}
			rows = append(rows, row)
		}
		table(w, ind+"  ", rows)
	}
	if len(accounts) > 0 {
		fmt.Fprintf(w, "%saccounts\n", ind)
		for _, d := range accounts {
			what := map[string]string{"account.exists": "exists", "account.nonce": "nonce", "account.codeHash": "code hash"}[d.Kind]
			if what == "" {
				what = d.Kind
			}
			fmt.Fprintf(w, "%s  %s  %s: chain %s, this build %s\n", ind, r.labelAddr(d.Where), what, d.Chain, d.Ours)
		}
	}
	if len(storage) > 0 {
		fmt.Fprintf(w, "%sstorage\n", ind)
		rows := [][]string{{"", "slot", "chain → this build"}}
		for _, d := range storage {
			addr, slot, ok := strings.Cut(d.Where, " slot ")
			if !ok || !common.IsHexAddress(addr) {
				rows = append(rows, []string{d.Where, "", d.Chain + " → " + d.Ours})
				continue
			}
			rows = append(rows, []string{r.labelAddr(addr), shortWord(common.HexToHash(slot)),
				wordPair(common.HexToHash(d.Chain), common.HexToHash(d.Ours))})
		}
		table(w, ind+"  ", rows)
	}
}

// labelAddr labels s when it is an address and returns it unchanged otherwise.
func (r *BlockReport) labelAddr(s string) string {
	if !common.IsHexAddress(s) {
		return s
	}
	return addrLabel(common.HexToAddress(s), r.Coinbase)
}

// renderSysTx prints one system transaction: a line naming the call and the
// arguments that agree, then a row per differing field.
func (r *BlockReport) renderSysTx(w io.Writer, ind string, g []Diff) {
	title := "system tx"
	if where := g[0].Where; where != "" {
		title = where
	}
	fields := g
	if lead := g[0]; lead.Kind == "systx" {
		fields = g[1:]
		p := lead.sys
		if p == nil || p.chain == nil || p.ours == nil {
			fmt.Fprintf(w, "%s%s:\n%s  chain       %s\n%s  this build  %s\n", ind, title, ind, lead.Chain, ind, lead.Ours)
			return
		}
		fmt.Fprintf(w, "%s%s: %s\n", ind, title, r.describeCall(p))
	} else {
		fmt.Fprintf(w, "%s%s:\n", ind, title)
	}
	rows := [][]string{{"", "chain", "this build", "difference"}}
	for _, d := range fields {
		field := strings.TrimPrefix(d.Kind, "systx.")
		rows = append(rows, r.sysFieldRow(field, d.Chain, d.Ours))
	}
	if len(rows) > 1 {
		table(w, ind+"  ", rows)
	}
}

func (r *BlockReport) describeCall(p *sysTxPair) string {
	c, o := p.chain, p.ours
	var b strings.Builder
	b.WriteString(c.name())
	if c.decoded && c.method != "" {
		b.WriteString("()")
	}
	if c.to != nil {
		b.WriteString(" → " + addrLabel(*c.to, r.Coinbase))
	}
	if c.decoded && o.decoded && c.method == o.method && len(c.args) == len(o.args) {
		var same []string
		for i := range c.args {
			if cv := formatArg(c.args[i].Value); cv == formatArg(o.args[i].Value) {
				same = append(same, c.args[i].Name+" "+r.labelAddr(cv))
			}
		}
		if len(same) > 0 {
			b.WriteString(", " + strings.Join(same, ", ") + " (same on both sides)")
		}
	}
	return b.String()
}

// weiArgs are the decoded system-call arguments known to be wei amounts. Only
// these are shown as CHZ; the tool does not guess the scale of anything else.
var weiArgs = map[string]bool{
	"value":                  true,
	"deposit.newTotalSupply": true,
}

func (r *BlockReport) sysFieldRow(field, chain, ours string) []string {
	name := field
	if i := strings.LastIndexByte(field, '.'); i >= 0 {
		name = field[i+1:]
	}
	c, o := parseInt(chain), parseInt(ours)
	switch {
	case weiArgs[field] && c != nil && o != nil:
		return []string{name, formatWei(c), formatWei(o), weiDelta(c, o)}
	case field == "nonce" && c != nil && o != nil:
		return []string{name, chain, ours, fmt.Sprintf("%+d", new(big.Int).Sub(o, c))}
	case c != nil && o != nil:
		return []string{name, chain, ours, ratio(c, o)}
	default:
		return []string{name, r.labelAddr(chain), r.labelAddr(ours), ""}
	}
}

func receiptLine(d Diff) string {
	tx, rest, _ := strings.Cut(d.Where, ": ")
	switch d.Kind {
	case "tx.count":
		return fmt.Sprintf("transactions: chain %s, this build %s", d.Chain, d.Ours)
	case "tx.hash":
		return fmt.Sprintf("%s hash: chain %s, this build %s", d.Where, d.Chain, d.Ours)
	case "tx.status":
		return fmt.Sprintf("%s  status: chain %s, this build %s", d.Where, statusName(d.Chain), statusName(d.Ours))
	case "tx.gasUsed":
		return fmt.Sprintf("%s  gas used: chain %s, this build %s%s", d.Where, d.Chain, d.Ours, intDelta(d.Chain, d.Ours))
	case "tx.logs":
		if wd := d.word; wd != nil {
			more := ""
			if wd.More > 0 {
				more = fmt.Sprintf("  (%d more word%s differ)", wd.More, plural(wd.More))
			}
			return fmt.Sprintf("%s  %s: %s%s", tx, wd.What, wordPair(wd.Chain, wd.Ours), more)
		}
		return tx + "  " + rest
	}
	return d.String()
}

func totalsLine(d Diff) string {
	switch d.Kind {
	case "block.gasUsed":
		return fmt.Sprintf("gas used: chain %s, this build %s%s", d.Chain, d.Ours, intDelta(d.Chain, d.Ours))
	case "block.bloom":
		return "logs bloom differs"
	case "block.receiptsRoot":
		return fmt.Sprintf("receipts root: chain %s, this build %s", d.Chain, d.Ours)
	case "block.stateRoot":
		return fmt.Sprintf("state root: chain %s, this build %s", d.Chain, d.Ours)
	}
	return d.String()
}

func statusName(s string) string {
	switch s {
	case "1":
		return "1 (success)"
	case "0":
		return "0 (failed)"
	}
	return s
}

// ---------------------------------------------------------------------------
// Values
// ---------------------------------------------------------------------------

var (
	weiPerCHZ = big.NewInt(params.Ether)
	// Below one gwei an amount reads better in wei than as 0.000000000…
	weiThreshold = big.NewInt(1e9)
)

func parseInt(s string) *big.Int {
	v, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return nil
	}
	return v
}

// formatCHZ renders wei as CHZ, exactly: thousands separators, every significant
// decimal, trailing zeros trimmed.
func formatCHZ(wei *big.Int) string {
	sign := ""
	if wei.Sign() < 0 {
		sign = "-"
	}
	q, rem := new(big.Int).QuoRem(new(big.Int).Abs(wei), weiPerCHZ, new(big.Int))
	s := sign + thousands(q.String())
	if rem.Sign() != 0 {
		s += "." + strings.TrimRight(fmt.Sprintf("%018s", rem.String()), "0")
	}
	return s
}

// formatWei renders an amount with its unit: CHZ, or wei below one gwei.
func formatWei(wei *big.Int) string {
	if new(big.Int).Abs(wei).Cmp(weiThreshold) < 0 {
		return thousands(wei.String()) + " wei"
	}
	return formatCHZ(wei) + " CHZ"
}

// weiDelta is ours-chain as a signed amount, with the change in percent.
func weiDelta(chain, ours *big.Int) string {
	delta := new(big.Int).Sub(ours, chain)
	s := formatWei(delta)
	if delta.Sign() >= 0 {
		s = "+" + s
	}
	if chain.Sign() != 0 {
		s += " (" + percent(delta, chain) + ")"
	}
	return s
}

func percent(delta, base *big.Int) string {
	p, _ := new(big.Float).Quo(new(big.Float).SetInt(delta), new(big.Float).SetInt(base)).Float64()
	p *= 100
	// Two decimals, or as many as it takes to show two significant digits.
	decimals := 2
	if a := math.Abs(p); a != 0 && a < 0.01 {
		decimals = 1 - int(math.Floor(math.Log10(a)))
	}
	return fmt.Sprintf("%+.*f%%", decimals, p)
}

// ratio is ours/chain, for numbers whose scale the tool does not know.
func ratio(chain, ours *big.Int) string {
	if chain.Sign() == 0 {
		return ""
	}
	q, _ := new(big.Float).Quo(new(big.Float).SetInt(ours), new(big.Float).SetInt(chain)).Float64()
	return fmt.Sprintf("×%.3g", q)
}

func intDelta(chain, ours string) string {
	c, o := parseInt(chain), parseInt(ours)
	if c == nil || o == nil {
		return ""
	}
	return fmt.Sprintf(" (%+d)", new(big.Int).Sub(o, c))
}

// thousands puts separators into a string of decimal digits, with an optional
// leading minus sign.
func thousands(digits string) string {
	if strings.HasPrefix(digits, "-") {
		return "-" + thousands(digits[1:])
	}
	if len(digits) <= 3 {
		return digits
	}
	var b strings.Builder
	head := len(digits) % 3
	if head > 0 {
		b.WriteString(digits[:head])
	}
	for i := head; i < len(digits); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(digits[i : i+3])
	}
	return b.String()
}

// wordPair shows two 32-byte words (storage values, log words). When both fit in
// 128 bits they are numbers, shown in decimal with the difference: that is what
// makes e.g. the total supply in a Tokenomics slot readable. Otherwise they are
// packed data, shown in hex with the leading bytes they share written once.
func wordPair(chain, ours common.Hash) string {
	c, o := chain.Big(), ours.Big()
	if c.BitLen() <= 128 && o.BitLen() <= 128 {
		return fmt.Sprintf("%s → %s (%+d)", c, o, new(big.Int).Sub(o, c))
	}
	k := 0
	for k < common.HashLength && chain[k] == ours[k] {
		k++
	}
	prefix := bytes.TrimLeft(chain[:k], "\x00")
	if len(prefix) == 0 {
		return fmt.Sprintf("%#x → %#x", c, o)
	}
	return fmt.Sprintf("%#x[%x → %x]  (high %d bytes equal)", prefix, chain[k:], ours[k:], k)
}

// shortWord abbreviates a storage slot: small ones in full, hashed ones by their ends.
func shortWord(h common.Hash) string {
	s := fmt.Sprintf("%x", h.Big())
	if len(s) <= 10 {
		return "0x" + s
	}
	full := fmt.Sprintf("%x", h[:])
	return "0x" + full[:4] + "…" + full[len(full)-4:]
}

// ---------------------------------------------------------------------------
// Addresses
// ---------------------------------------------------------------------------

var addressLabels = map[common.Address]string{
	common.HexToAddress(systemcontract.ValidatorContract):    "validator set",
	common.HexToAddress(systemcontract.SlashContract):        "slash",
	common.HexToAddress(systemcontract.SystemRewardContract): "system reward",
	systemcontract.StakingPoolContractAddress:                "staking pool",
	systemcontract.GovernanceContractAddress:                 "governance",
	systemcontract.ChainConfigContractAddress:                "chain config",
	systemcontract.RuntimeUpgradeContractAddress:             "runtime upgrade",
	systemcontract.DeployerProxyContractAddress:              "deployer proxy",
	systemcontract.TokenomicsContractAddress:                 "Tokenomics",
}

func label(a, coinbase common.Address) string {
	var names []string
	if l, ok := addressLabels[a]; ok {
		names = append(names, l)
	}
	switch {
	case a == pepper8.Pepper8RecipientAddress && a == pipe8.Pipe8RecipientAddress:
		names = append(names, "Pepper8/Pipe8 recipient")
	case a == pepper8.Pepper8RecipientAddress:
		names = append(names, "Pepper8 recipient")
	case a == pipe8.Pipe8RecipientAddress:
		names = append(names, "Pipe8 recipient")
	}
	if a == coinbase && a != (common.Address{}) {
		names = append(names, "coinbase")
	}
	return strings.Join(names, ", ")
}

// shortAddr abbreviates an address: 0x…7006 for the low system range, else 0x4dD7…B9d9.
func shortAddr(a common.Address) string {
	s := a.Hex()
	if strings.TrimLeft(s[2:38], "0") == "" {
		return "0x…" + s[38:]
	}
	return s[:6] + "…" + s[38:]
}

func addrLabel(a, coinbase common.Address) string {
	if l := label(a, coinbase); l != "" {
		return shortAddr(a) + " " + l
	}
	return shortAddr(a)
}

// table prints rows with aligned columns; the first row is the header.
func table(w io.Writer, ind string, rows [][]string) {
	width := map[int]int{}
	for _, row := range rows {
		for i, cell := range row {
			width[i] = max(width[i], utf8.RuneCountInString(cell))
		}
	}
	for _, row := range rows {
		var b strings.Builder
		for i, cell := range row {
			b.WriteString(cell)
			if i < len(row)-1 {
				b.WriteString(strings.Repeat(" ", width[i]-utf8.RuneCountInString(cell)+2))
			}
		}
		fmt.Fprintf(w, "%s%s\n", ind, strings.TrimRight(b.String(), " "))
	}
}
