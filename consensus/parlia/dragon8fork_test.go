package parlia

import (
	"bufio"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"math/big"
	"os"
	"runtime"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	cmath "github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/common/systemcontract"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"golang.org/x/sys/cpu"
)

// COR-317: the legacy Dragon8 inflationPct is CPU-dependent, so import takes the
// block's value within a float-drift tolerance. See dragon8Fork.go.

const (
	// Golden Spicy schedule (config/embedded/spicy.json, COR-257): legacy Dragon8
	// runs from dragon8Time until the Dragon8Fix activation at block 14,670,432.
	spicyDragon8Time       = uint64(1714381800)
	spicyDragon8FixActive  = uint64(1717585240)
	dragon8LegacyGoldenTol = 4 * 1024 // measured drift, see dragon8LegacyMaxDriftSteps
)

// spicyLegacyDeposits are real Spicy Tokenomics deposits from the legacy Dragon8
// window, read from each block's deposit(validator, newTotalSupply, inflationPct)
// calldata and value: {number, time, newTotalSupply, value, inflationPct}. The
// chain's values match amd64 with FMA exactly; the comments give this code's
// result minus the chain's, in float steps, where another float path differs.
var spicyLegacyDeposits = []struct {
	number, time                        uint64
	newTotalSupply, value, inflationPct string
}{
	{13614088, 1714381800, "8888888962379496319128768581", "74379496319128768581", "8796119235579780096"},
	{13614089, 1714381803, "8888889036758991813487086819", "74379495494358318238", "8796119064439199744"},
	{13653800, 1714500936, "8891842070606190116810669256", "74346745639136964567", "8789326109116394496"}, // arm64 -1
	{13696159, 1714628013, "8894990584610521426948152209", "74311817729128632780", "8782087255339497472"}, // amd64 no-FMA +2
	{13738519, 1714755093, "8898137693507042507504277150", "74276894979747123472", "8774855519650360320"},
	{13780879, 1714882173, "8901283323203305793839517488", "74241978251604358042", "8767631065688556544"},
	{13823238, 1715009250, "8904427399748063868575249059", "74207068404662626486", "8760414056413449216"},
	{13865598, 1715136330, "8907570071847695291053953259", "74172163826447212203", "8753204143746033664"},
	{13907957, 1715265952, "8910711151744518984259691956", "74136043770386625902", "8745857489113692160"},
	{13947670, 1715386167, "8913654659014981229706937093", "74102815574547134609", "8739050743991953408"}, // arm64 -4
	{13950317, 1715394108, "8913850806281293963649251278", "74100635432740271530", "8738601341582109696"},
	{13992677, 1715521188, "8916988970282714674086481934", "74065749874867201247", "8731413392416765952"},
	{14035036, 1715648265, "8920125582632996621131016848", "74030871376644318074", "8724232850320498688"},
	{14077396, 1715775345, "8923260791693674721019211633", "73995998326670831424", "8717059368973124608"},
	{14119755, 1715902422, "8926394449704286271402200239", "73961132406777543172", "8709893279785967616"},
	{14162115, 1716029502, "8929526704889868222868643444", "73926272005996748810", "8702734237135911936"},
	{14204475, 1716156582, "8932657483523826820300876799", "73891417982671915562", "8695582403017640960"},
	{14246834, 1716294397, "8935786568337377212244403194", "73851440964525862374", "8687834561604046848"},
	{14289194, 1716421477, "8938914177433957239051126389", "73816601378773134354", "8680697730159991808"},
	{14331554, 1716548558, "8942040310860717989217124574", "73781767801217032171", "8673568028807625728"},
	{14373913, 1716692147, "8945164601533460432718767329", "73739069007563690488", "8665520807347709952"},
	{14416273, 1716819227, "8948287451019432185806991834", "73704251417135698777", "8658406443908745216"},
	{14458632, 1716948568, "8951408732326240760230201314", "73668363420966828731", "8651172857941139456"},
	{14500992, 1717075648, "8954528587010450253288026300", "73633559386978503135", "8644072941636288512"},
	{14543352, 1717202728, "8957646967536791389830212667", "73598762016338315657", "8636980174328143872"},
	{14585711, 1717329805, "8960763800624281647220343509", "73563972164700299620", "8629894716005660672"}, // arm64 +1, amd64 no-FMA +1
	{14628071, 1717456885, "8963879233720092985426499819", "73529188223789117433", "8622816224934583296"}, // arm64 +2, amd64 no-FMA +2
	{14670009, 1717582791, "8966962178792409341851257436", "73494713826418879825", "8615810155892996096"},
	{14670010, 1717582794, "8966962252287122347358109223", "73494713005506851787", "8615809989040588800"}, // arm64 -2
	{14670011, 1717582797, "8966962325781834531952929118", "73494712184594819895", "8615809822188184576"}, // arm64 -3
	{14670429, 1717585230, "8966993046367674972492480865", "73493809697123463387", "8615674506194677760"}, // arm64 -2, amd64 no-FMA -2
	{14670431, 1717585236, "8966993193355291904020457804", "73493808055310837614", "8615674172496316416"},
}

// The tolerance is pinned by value: shrinking it rejects real Spicy blocks on some
// CPU (13,947,670 is 4 steps off on arm64), widening it lets a block move the mint
// further than any float path can.
func TestDragon8LegacyToleranceGolden(t *testing.T) {
	if dragon8LegacyFloatStep != 1024 {
		t.Fatalf("dragon8LegacyFloatStep = %d, want 1024 (the float64 step in [2^62, 2^63))", dragon8LegacyFloatStep)
	}
	if got := dragon8LegacyMaxDriftSteps * dragon8LegacyFloatStep; got != dragon8LegacyGoldenTol {
		t.Fatalf("legacy Dragon8 tolerance = %d wei, want %d (measured, COR-317)", got, dragon8LegacyGoldenTol)
	}
}

// Every real deposit must re-derive exactly from the block's own inflationPct, be a
// value a float path can produce, and sit within the tolerance of this CPU's result.
func TestDragon8LegacySpicyDeposits(t *testing.T) {
	step := big.NewInt(1024)
	for _, d := range spicyLegacyDeposits {
		newTotalSupply := cmath.MustParseBig256(d.newTotalSupply)
		value := cmath.MustParseBig256(d.value)
		onchain := cmath.MustParseBig256(d.inflationPct)
		lastSupply := new(big.Int).Sub(newTotalSupply, value)

		if got := legacySupplyForBlock(lastSupply, onchain); got.Cmp(value) != 0 {
			t.Errorf("block %d: legacySupplyForBlock(%s, %s) = %s, chain minted %s", d.number, lastSupply, onchain, got, value)
		}
		if new(big.Int).Rem(onchain, step).Sign() != 0 {
			t.Errorf("block %d: on-chain inflationPct %s is not a multiple of 1024", d.number, onchain)
		}
		local := getInflationPct(d.time - spicyDragon8Time)
		if diff := new(big.Int).Sub(local, onchain); diff.CmpAbs(big.NewInt(dragon8LegacyGoldenTol)) > 0 {
			t.Errorf("block %d: getInflationPct = %s, chain %s, off by %s (> %d)", d.number, local, onchain, diff, dragon8LegacyGoldenTol)
		}
	}
}

// legacyWindowFile holds the chain's inflationPct for every legacy Dragon8 block on
// Spicy, written by gen_legacy_window.go from the blocks' own deposits.
const legacyWindowFile = "testdata/dragon8_legacy_window.bin.gz"

// legacyWindowBlock is one block of legacyWindowFile.
type legacyWindowBlock struct {
	time  uint64
	steps int64 // inflationPct / 1024
}

// readLegacyWindow decodes legacyWindowFile; its format is described in
// gen_legacy_window.go.
func readLegacyWindow(t *testing.T) []legacyWindowBlock {
	t.Helper()
	f, err := os.Open(legacyWindowFile)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(zr)
	var (
		blocks []legacyWindowBlock
		time   = spicyDragon8Time
		steps  int64
		delta  int64
	)
	for {
		dt, err := binary.ReadUvarint(r)
		if err == io.EOF {
			return blocks
		} else if err != nil {
			t.Fatalf("block %d: %v", spicyLegacyFirstBlock+len(blocks), err)
		}
		ddelta, err := binary.ReadVarint(r)
		if err != nil {
			t.Fatalf("block %d: %v", spicyLegacyFirstBlock+len(blocks), err)
		}
		time += dt
		delta += ddelta
		steps += delta
		blocks = append(blocks, legacyWindowBlock{time, steps})
	}
}

const (
	spicyLegacyFirstBlock = 13614088
	spicyLegacyLastBlock  = 14670431
)

// Every legacy Dragon8 block Spicy produced, not a sample, must sit within the
// tolerance of this CPU's getInflationPct: this is what a re-sync on this build
// would import. It fails if a Go release changes math.Exp/math.Pow, or the build
// runs a float path nobody measured (GOAMD64=v3, ppc64le, s390x, riscv64), by more
// than the tolerance anywhere in the window.
func TestDragon8LegacyWholeWindow(t *testing.T) {
	blocks := readLegacyWindow(t)

	// Anchors, so a broken encoding cannot pass by agreeing with nothing.
	if want := spicyLegacyLastBlock - spicyLegacyFirstBlock + 1; len(blocks) != want {
		t.Fatalf("%s holds %d blocks, want %d", legacyWindowFile, len(blocks), want)
	}
	if blocks[0].time != spicyDragon8Time {
		t.Fatalf("first block time %d, want spicyDragon8Time %d", blocks[0].time, spicyDragon8Time)
	}
	if last := blocks[len(blocks)-1].time; last >= spicyDragon8FixActive {
		t.Fatalf("last block time %d is not before the Dragon8Fix activation %d", last, spicyDragon8FixActive)
	}
	for _, d := range spicyLegacyDeposits {
		b := blocks[d.number-spicyLegacyFirstBlock]
		pct := new(big.Int).Mul(big.NewInt(b.steps), big.NewInt(1024))
		if b.time != d.time || pct.Cmp(cmath.MustParseBig256(d.inflationPct)) != 0 {
			t.Errorf("block %d: file has time %d, inflationPct %s; deposit has time %d, inflationPct %s",
				d.number, b.time, pct, d.time, d.inflationPct)
		}
	}

	// The file stores inflationPct/1024, so every on-chain value is a multiple of the
	// float step by construction; the generator rejects any that is not.
	var (
		drifted   int
		hist      = map[int64]int{}
		worst     int64
		worstAt   int
		worstPct  *big.Int
		worstHave int64
		step      = big.NewInt(1024)
	)
	for i, b := range blocks {
		local := getInflationPct(b.time - spicyDragon8Time)
		diff := new(big.Int).Sub(local, new(big.Int).Mul(big.NewInt(b.steps), step))
		if diff.Sign() == 0 {
			continue
		}
		drifted++
		// A value off the float grid is reported as a drift past the tolerance.
		d := new(big.Int).Quo(diff, step).Int64()
		if new(big.Int).Rem(diff, step).Sign() != 0 {
			d += int64(diff.Sign()) * (dragon8LegacyGoldenTol/1024 + 1)
		}
		hist[d]++
		if abs := max(d, -d); abs > max(worst, -worst) {
			worst, worstAt, worstPct, worstHave = d, spicyLegacyFirstBlock+i, local, b.steps*1024
		}
	}
	arch := runtime.GOARCH
	if arch == "amd64" {
		if cpu.X86.HasFMA {
			arch += " (FMA)"
		} else {
			arch += " (no FMA)"
		}
	}
	t.Logf("%s: %d of %d legacy blocks drift, worst %d steps at block %d; drift histogram (steps: blocks) %v",
		arch, drifted, len(blocks), worst, worstAt, hist)
	if max(worst, -worst)*1024 > dragon8LegacyGoldenTol {
		t.Fatalf("%s: block %d: getInflationPct = %s, chain %d, %d steps off (tolerance %d): a re-sync on this build would reject it",
			arch, worstAt, worstPct, worstHave, worst, dragon8LegacyGoldenTol/1024)
	}
}

// The multiple-of-1024 check is only sound while every legacy value lies in
// [2^62, 2^63). getInflationPct decreases, so both ends of the window bound it.
func TestDragon8LegacyWindowInFloatStepRange(t *testing.T) {
	lo, hi := new(big.Int).Lsh(big.NewInt(1), 62), new(big.Int).Lsh(big.NewInt(1), 63)
	for _, secs := range []uint64{0, spicyDragon8FixActive - spicyDragon8Time} {
		pct := getInflationPct(secs)
		if pct.Cmp(lo) < 0 || pct.Cmp(hi) >= 0 {
			t.Errorf("getInflationPct(%d) = %s outside [2^62, 2^63): dragon8LegacyFloatStep no longer holds", secs, pct)
		}
	}
}

// legacyDepositTx builds the Tokenomics deposit system tx as distributeToTokenomics does.
func legacyDepositTx(t *testing.T, p *Parlia, nonce uint64, val common.Address, newTotalSupply, inflationPct, value *big.Int) *types.Transaction {
	t.Helper()
	data, err := p.tokenomicsABI.Pack("deposit", val, newTotalSupply, inflationPct)
	if err != nil {
		t.Fatalf("pack deposit: %v", err)
	}
	return types.NewTransaction(nonce, systemcontract.TokenomicsContractAddress, value, math.MaxUint64/2, big.NewInt(0), data)
}

func TestLegacyInflationPct(t *testing.T) {
	p := newDragon8TestEngine(t, dragon8TestConfig(nil, nil))
	header := &types.Header{Number: big.NewInt(14670010)}
	val := common.HexToAddress("0x01")
	local := cmath.MustParseBig256("8615809989040588800")
	shifted := func(steps int64) *big.Int {
		return new(big.Int).Add(local, big.NewInt(steps*1024))
	}
	deposit := func(pct *big.Int) *types.Transaction {
		return legacyDepositTx(t, p, 0, val, big.NewInt(1), pct, big.NewInt(1))
	}
	txs := func(list ...*types.Transaction) *[]*types.Transaction { return &list }

	other := common.HexToAddress("0x02")
	wrongSelector := append([]byte{0xde, 0xad, 0xbe, 0xef}, deposit(shifted(1)).Data()[4:]...)
	for _, tc := range []struct {
		name     string
		received *[]*types.Transaction
		want     *big.Int
		wantErr  bool
	}{
		{"same value", txs(deposit(local)), local, false},
		{"+1 step", txs(deposit(shifted(1))), shifted(1), false},
		{"-2 steps", txs(deposit(shifted(-2))), shifted(-2), false},
		{"+4 steps", txs(deposit(shifted(4))), shifted(4), false},
		{"-4 steps", txs(deposit(shifted(-4))), shifted(-4), false},
		{"+5 steps", txs(deposit(shifted(5))), nil, true},
		{"-5 steps", txs(deposit(shifted(-5))), nil, true},
		{"within tolerance, not a float value", txs(deposit(new(big.Int).Add(local, big.NewInt(512)))), nil, true},
		{"nil list", nil, local, false},
		{"empty list", txs(), local, false},
		{"nil first element", txs(nil, deposit(shifted(1))), local, false},
		{"not Tokenomics", txs(types.NewTransaction(0, other, big.NewInt(1), 0, big.NewInt(0), deposit(shifted(1)).Data())), local, false},
		{"wrong selector", txs(types.NewTransaction(0, systemcontract.TokenomicsContractAddress, big.NewInt(1), 0, big.NewInt(0), wrongSelector)), local, false},
		{"truncated calldata", txs(types.NewTransaction(0, systemcontract.TokenomicsContractAddress, big.NewInt(1), 0, big.NewInt(0), tokenomicsDepositSelector[:])), local, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var before int
			if tc.received != nil {
				before = len(*tc.received)
			}
			got, err := p.legacyInflationPct(local, tc.received, header)
			if tc.wantErr {
				if !errors.Is(err, errDragon8LegacyDrift) {
					t.Fatalf("err = %v, want errDragon8LegacyDrift", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.Cmp(tc.want) != 0 {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
			if tc.received != nil && len(*tc.received) != before {
				t.Fatal("legacyInflationPct consumed a received transaction; it must only peek")
			}
		})
	}
}

// An imported legacy block whose deposit carries a drifted inflationPct is accepted,
// with the mint recomputed from our own supply read; past the tolerance it is not,
// and the rest of the deposit is still compared in full. The drift counter moves
// only for a deposit that passed that comparison. It is global state, so this test
// reads deltas and must not run in parallel.
func TestDistributeIncomingLegacyDragon8ImportDrift(t *testing.T) {
	// Spicy 14,670,010: real time and pre-block supply.
	const blockTime = uint64(1717582794)
	lastSupply := new(big.Int).Sub(
		cmath.MustParseBig256("8966962252287122347358109223"),
		cmath.MustParseBig256("73494713005506851787"))

	h := newDistHarness(t)
	cfg := distChainConfig(distForkDragon8, spicyDragon8Time, 0, 0, 0)
	val := common.HexToAddress("0xbdbf08393b66130b4b243863150a265b2a5df642")

	local := getInflationPct(blockTime - spicyDragon8Time)
	// run imports one block and checks how far it moved the drift counter.
	run := func(t *testing.T, received *types.Transaction, wantCounted int64) ([]*types.Transaction, error) {
		t.Helper()
		before := dragon8LegacyDriftCounter.Snapshot().Count()
		txs, err := runLegacyDragon8Block(t, h, cfg, blockTime, lastSupply, val, received, systemTxImporting)
		if got := dragon8LegacyDriftCounter.Snapshot().Count() - before; got != wantCounted {
			t.Errorf("drift counter moved by %d, want %d", got, wantCounted)
		}
		return txs, err
	}
	// blockDeposit builds the deposit a block minting extra wei past the legacy formula carries.
	blockDeposit := func(pct *big.Int, extra int64) (*types.Transaction, *big.Int) {
		amount := new(big.Int).Add(legacySupplyForBlock(lastSupply, pct), big.NewInt(extra))
		return legacyDepositTx(t, h.engine, 0, val, new(big.Int).Add(lastSupply, amount), pct, amount), amount
	}

	t.Run("+1 step accepted", func(t *testing.T) {
		pct := new(big.Int).Add(local, big.NewInt(dragon8LegacyFloatStep))
		received, amount := blockDeposit(pct, 0)
		if amount.Cmp(legacySupplyForBlock(lastSupply, local)) == 0 {
			t.Fatal("test setup: a one-step drift must change the mint for this test to mean anything")
		}
		txs, err := run(t, received, 1)
		if err != nil {
			t.Fatalf("distributeIncoming rejected a deposit one float step off: %v", err)
		}
		if len(txs) != 1 || txs[0].Hash() != received.Hash() {
			t.Fatalf("rebuilt system txs %v do not match the block's deposit %s", txs, received.Hash())
		}
	})
	t.Run("+5 steps rejected", func(t *testing.T) {
		received, _ := blockDeposit(new(big.Int).Add(local, big.NewInt(5*dragon8LegacyFloatStep)), 0)
		if _, err := run(t, received, 0); !errors.Is(err, errDragon8LegacyDrift) {
			t.Fatalf("err = %v, want errDragon8LegacyDrift", err)
		}
	})
	t.Run("same value not counted", func(t *testing.T) {
		received, _ := blockDeposit(local, 0)
		if _, err := run(t, received, 0); err != nil {
			t.Fatalf("distributeIncoming rejected an exact deposit: %v", err)
		}
	})
	t.Run("drifted pct with inflated mint rejected", func(t *testing.T) {
		pct := new(big.Int).Add(local, big.NewInt(dragon8LegacyFloatStep))
		received, _ := blockDeposit(pct, 1)
		var mismatch *SystemTxMismatchError
		if _, err := run(t, received, 0); !errors.As(err, &mismatch) {
			t.Fatalf("err = %v, want a SystemTxMismatchError", err)
		}
	})
}

// runLegacyDragon8Block runs distributeIncoming in mode for one legacy Dragon8 block
// at blockTime under cfg, with lastSupply as the Tokenomics supply read and received
// as the block's only system transaction. The coinbase is h.addrs[0], authorized so
// mining mode can sign.
func runLegacyDragon8Block(tb testing.TB, h *distHarness, cfg *params.ChainConfig, blockTime uint64, lastSupply *big.Int,
	val common.Address, received *types.Transaction, mode systemTxMode) ([]*types.Transaction, error) {
	tb.Helper()
	h.engine.chainConfig = cfg
	h.backend.config = cfg
	h.backend.supply = lastSupply
	h.backend.fail = false
	coinbase := h.addrs[0]
	h.engine.Authorize(coinbase, nil, distSignerFn(h.keys[0], h.engine.signer))

	parent := &types.Header{Number: big.NewInt(distBlockNumber - 1), Time: blockTime - 3, Difficulty: big.NewInt(2), GasLimit: distGasLimit, Extra: make([]byte, extraVanity)}
	header := &types.Header{Number: big.NewInt(distBlockNumber), ParentHash: parent.Hash(), Time: blockTime, Coinbase: coinbase,
		Difficulty: big.NewInt(2), GasLimit: distGasLimit, BaseFee: big.NewInt(distBaseFee), Extra: make([]byte, extraVanity)}
	h.backend.header = parent
	cx := chainContext{ChainHeaderReader: &prepareTestChainReader{config: cfg, genesis: parent,
		headers: map[common.Hash]*types.Header{parent.Hash(): parent}}, parlia: h.engine}
	sdb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		tb.Fatalf("state.New: %v", err)
	}
	var (
		txs      []*types.Transaction
		receipts []*types.Receipt
		usedGas  uint64
	)
	receivedTxs := []*types.Transaction{received}
	err = h.engine.distributeIncoming(val, sdb, header, cx, &txs, &receipts, &receivedTxs, &usedGas, mode, nil)
	return txs, err
}
