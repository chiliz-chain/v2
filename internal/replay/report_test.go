package replay

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/systemcontract"
	"github.com/ethereum/go-ethereum/consensus/parlia"
	"github.com/stretchr/testify/require"
)

func TestFormatCHZ(t *testing.T) {
	for _, tc := range []struct{ wei, chz, amount string }{
		{"0", "0", "0 wei"},
		{"1", "0.000000000000000001", "1 wei"},
		{"-1", "-0.000000000000000001", "-1 wei"},
		{"999999999", "0.000000000999999999", "999,999,999 wei"},
		{"-100", "-0.0000000000000001", "-100 wei"},
		{"-1000", "-0.000000000000001", "-1,000 wei"},
		{"-123456", "-0.000000000000123456", "-123,456 wei"},
		{"1000000000", "0.000000001", "0.000000001 CHZ"},
		{"1000000000000000000", "1", "1 CHZ"},
		{"8888888888000000000000000000", "8,888,888,888", "8,888,888,888 CHZ"},
		{"8966962252287122347358109223", "8,966,962,252.287122347358109223", "8,966,962,252.287122347358109223 CHZ"},
		{"-78073364287122347358109223", "-78,073,364.287122347358109223", "-78,073,364.287122347358109223 CHZ"},
		{"123000000000000000", "0.123", "0.123 CHZ"},
	} {
		v, ok := new(big.Int).SetString(tc.wei, 10)
		require.True(t, ok)
		require.Equal(t, tc.chz, formatCHZ(v), tc.wei)
		require.Equal(t, tc.amount, formatWei(v), tc.wei)
	}
}

func TestWeiDelta(t *testing.T) {
	d := func(c, o int64) string { return weiDelta(big.NewInt(c), big.NewInt(o)) }
	require.Equal(t, "-1 wei (-0.000100%)", d(1003124, 1003123))
	require.Equal(t, "+0 wei (+0.00%)", d(5, 5))
	require.Equal(t, "+5 wei", d(0, 5), "no percent of zero")
	require.Equal(t, "-100 wei (-0.0100%)", d(1000100, 1000000))
	require.Equal(t, "+1 CHZ (+100.00%)", d(1e18, 2e18))
}

// TestFormatGolden pins the rendered report: the headline, the system-tx table,
// that the informational pass does not repeat the rejected system tx, CHZ amounts
// (exact, down to 1 wei), address labels and storage words.
func TestFormatGolden(t *testing.T) {
	var (
		tokenomics = systemcontract.TokenomicsContractAddress
		validators = common.HexToAddress(systemcontract.ValidatorContract)
		coinbase   = common.HexToAddress("0x4dD74707f22b74EC872CA6AEB2a065E3d006B9d9")
		other      = common.HexToAddress("0x060eA461Cf7E78A38400dE9255687beb9b2c7298")
		bigInt     = func(s string) *big.Int { v, _ := new(big.Int).SetString(s, 10); return v }
		call       = func(supply, pct string) *sysCall {
			return &sysCall{to: &tokenomics, method: "deposit", decoded: true, args: []parlia.SystemCallArg{
				{Name: "validatorAddress", Value: coinbase},
				{Name: "newTotalSupply", Value: bigInt(supply)},
				{Name: "inflationPct", Value: bigInt(pct)},
			}}
		}
		pair = &sysTxPair{
			chain: call("8966962252287122347358109223", "8615809989040588800"),
			ours:  call("8888888888000000000000000000", "87961192355797800"),
		}
		systx = func(where string) []Diff {
			return []Diff{
				{Kind: "systx", Where: where, Chain: "[chain]", Ours: "[ours]", sys: pair},
				{Kind: "systx.value", Where: where, Chain: "73494713005506851787", Ours: "74379496319128800000"},
				{Kind: "systx.deposit.newTotalSupply", Where: where, Chain: "8966962252287122347358109223", Ours: "8888888888000000000000000000"},
				{Kind: "systx.deposit.inflationPct", Where: where, Chain: "8615809989040588800", Ours: "87961192355797800"},
			}
		}
	)
	rep := &BlockReport{
		Number: 14670010, Hash: common.HexToHash("0xe8b4c962000000000000000000000000000000000000000000000000000000ff"), Coinbase: coinbase, Txs: 1,
		Verdict: VerdictMismatch,
		Diffs:   systx(""),
		Info: append(systx("system tx 0"),
			Diff{Kind: "tx.logs", Where: "tx 0 0x2d0097cf…: log 0 data: …", word: &wordDiff{
				What:  "log 0, data word 1",
				Chain: common.HexToHash("0x2c9f5f8b8db52552f"), Ours: common.HexToHash("0x2ce4227bacc645082"),
			}},
			Diff{Kind: "account.balance", Where: validators.Hex(), Chain: "50476865311122657188568491", Ours: "50476865886231811042834830"},
			Diff{Kind: "account.balance", Where: tokenomics.Hex(), Chain: "1003124", Ours: "1003123"},
			Diff{Kind: "account.balance", Where: other.Hex(), Chain: "27356884562849619542330313", Ours: "27356884872523779310012188"},
			Diff{Kind: "storage", Where: validators.Hex() + " slot 0xef85ed683469e851ea50eb3b7fbd553774add06b94f925ba9996a75fdde405a8",
				Chain: "0x07d0000000000000000000000002d358f0e3ce7f0000076f79d469e84db00027", Ours: "0x07d0000000000000000000000002d358f0e3ce7f0000076f81cf9ca2c43f1c0a"},
			Diff{Kind: "storage", Where: tokenomics.Hex() + " slot 0x0000000000000000000000000000000000000000000000000000000000000066",
				Chain: "0x00000000000000000000000000000000000000001cf94c1db9ec353d130b3e27", Ours: "0x00000000000000000000000000000000000000001cb8b7702ae75fb695e00000"},
		),
	}
	var buf bytes.Buffer
	rep.Format(&buf, false)
	require.Equal(t, golden, buf.String())

	// -v appends the raw lines, including the deduplicated ones.
	buf.Reset()
	rep.Format(&buf, true)
	require.Contains(t, buf.String(), "\n  raw:\n    systx: chain [chain], this build [ours]\n")
	require.Contains(t, buf.String(), "\n    info: systx.deposit.inflationPct system tx 0: chain 8615809989040588800, this build 87961192355797800\n")
}

const golden = `block 14670010 0xe8b4c962…, 1 tx — MISMATCH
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
      0x060e…7298            27,356,884.562849619542330313 CHZ  27,356,884.872523779310012188 CHZ  +0.309674159767681875 CHZ (+0.0000011%)
    storage
                             slot         chain → this build
      0x…1000 validator set  0xef85…05a8  0x07d0000000000000000000000002d358f0e3ce7f0000076f[79d469e84db00027 → 81cf9ca2c43f1c0a]  (high 24 bytes equal)
      0x…7006 Tokenomics     0x66         8966962252287122347358109223 → 8888888888000000000000000000 (-78073364287122347358109223)
`

func TestHeadline(t *testing.T) {
	line := func(diffs ...Diff) string {
		rep := &BlockReport{Verdict: VerdictMismatch, Diffs: diffs}
		s, _ := rep.headline()
		return s
	}
	require.Equal(t, "Execution fails: boom", line(Diff{Kind: "process", Where: "boom"}))
	require.Equal(t, "Header check fails: bad seal", line(Diff{Kind: "header", Where: "bad seal"}))
	require.Equal(t, "3 differences (1 in transactions, 1 in block totals, 1 in state).", line(
		Diff{Kind: "tx.gasUsed", Where: "tx 0", Chain: "21000", Ours: "21001"},
		Diff{Kind: "block.gasUsed", Chain: "21000", Ours: "21001"},
		Diff{Kind: "account.balance", Where: "0x0000000000000000000000000000000000007006", Chain: "1", Ours: "2"},
	))
}
