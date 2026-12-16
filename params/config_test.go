// Copyright 2017 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package params

import (
	"math"
	"math/big"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCheckCompatible(t *testing.T) {
	type test struct {
		stored, new   *ChainConfig
		headBlock     uint64
		headTimestamp uint64
		wantErr       *ConfigCompatError
	}
	tests := []test{
		{stored: AllEthashProtocolChanges, new: AllEthashProtocolChanges, headBlock: 0, headTimestamp: 0, wantErr: nil},
		{stored: AllEthashProtocolChanges, new: AllEthashProtocolChanges, headBlock: 0, headTimestamp: uint64(time.Now().Unix()), wantErr: nil},
		{stored: AllEthashProtocolChanges, new: AllEthashProtocolChanges, headBlock: 100, wantErr: nil},
		{
			stored:    &ChainConfig{EIP150Block: big.NewInt(10)},
			new:       &ChainConfig{EIP150Block: big.NewInt(20)},
			headBlock: 9,
			wantErr:   nil,
		},
		{
			stored:    AllEthashProtocolChanges,
			new:       &ChainConfig{HomesteadBlock: nil},
			headBlock: 3,
			wantErr: &ConfigCompatError{
				What:          "Homestead fork block",
				StoredBlock:   big.NewInt(0),
				NewBlock:      nil,
				RewindToBlock: 0,
			},
		},
		{
			stored:    AllEthashProtocolChanges,
			new:       &ChainConfig{HomesteadBlock: big.NewInt(1)},
			headBlock: 3,
			wantErr: &ConfigCompatError{
				What:          "Homestead fork block",
				StoredBlock:   big.NewInt(0),
				NewBlock:      big.NewInt(1),
				RewindToBlock: 0,
			},
		},
		{
			stored:    &ChainConfig{HomesteadBlock: big.NewInt(30), EIP150Block: big.NewInt(10)},
			new:       &ChainConfig{HomesteadBlock: big.NewInt(25), EIP150Block: big.NewInt(20)},
			headBlock: 25,
			wantErr: &ConfigCompatError{
				What:          "EIP150 fork block",
				StoredBlock:   big.NewInt(10),
				NewBlock:      big.NewInt(20),
				RewindToBlock: 9,
			},
		},
		{
			stored:    &ChainConfig{ConstantinopleBlock: big.NewInt(30)},
			new:       &ChainConfig{ConstantinopleBlock: big.NewInt(30), PetersburgBlock: big.NewInt(30)},
			headBlock: 40,
			wantErr:   nil,
		},
		{
			stored:    &ChainConfig{ConstantinopleBlock: big.NewInt(30)},
			new:       &ChainConfig{ConstantinopleBlock: big.NewInt(30), PetersburgBlock: big.NewInt(31)},
			headBlock: 40,
			wantErr: &ConfigCompatError{
				What:          "Petersburg fork block",
				StoredBlock:   nil,
				NewBlock:      big.NewInt(31),
				RewindToBlock: 30,
			},
		},
		{
			stored:        &ChainConfig{ShanghaiTime: newUint64(10)},
			new:           &ChainConfig{ShanghaiTime: newUint64(20)},
			headTimestamp: 9,
			wantErr:       nil,
		},
		{
			stored:        &ChainConfig{ShanghaiTime: newUint64(10)},
			new:           &ChainConfig{ShanghaiTime: newUint64(20)},
			headTimestamp: 25,
			wantErr: &ConfigCompatError{
				What:         "Shanghai fork timestamp",
				StoredTime:   newUint64(10),
				NewTime:      newUint64(20),
				RewindToTime: 9,
			},
		},
	}

	for _, test := range tests {
		err := test.stored.CheckCompatible(test.new, test.headBlock, test.headTimestamp)
		if !reflect.DeepEqual(err, test.wantErr) {
			t.Errorf("error mismatch:\nstored: %v\nnew: %v\nheadBlock: %v\nheadTimestamp: %v\nerr: %v\nwant: %v", test.stored, test.new, test.headBlock, test.headTimestamp, err, test.wantErr)
		}
	}
}

func TestConfigRules(t *testing.T) {
	c := &ChainConfig{
		LondonBlock:  new(big.Int),
		ShanghaiTime: newUint64(500),
	}
	var stamp uint64
	if r := c.Rules(big.NewInt(0), true, stamp); r.IsShanghai {
		t.Errorf("expected %v to not be shanghai", stamp)
	}
	stamp = 500
	if r := c.Rules(big.NewInt(0), true, stamp); !r.IsShanghai {
		t.Errorf("expected %v to be shanghai", stamp)
	}
	stamp = math.MaxInt64
	if r := c.Rules(big.NewInt(0), true, stamp); !r.IsShanghai {
		t.Errorf("expected %v to be shanghai", stamp)
	}
}

func TestTimestampCompatError(t *testing.T) {
	require.Equal(t, new(ConfigCompatError).Error(), "")

	errWhat := "Shanghai fork timestamp"
	require.Equal(t, newTimestampCompatError(errWhat, nil, newUint64(1681338455)).Error(),
		"mismatching Shanghai fork timestamp in database (have timestamp nil, want timestamp 1681338455, rewindto timestamp 1681338454)")

	require.Equal(t, newTimestampCompatError(errWhat, newUint64(1681338455), nil).Error(),
		"mismatching Shanghai fork timestamp in database (have timestamp 1681338455, want timestamp nil, rewindto timestamp 1681338454)")

	require.Equal(t, newTimestampCompatError(errWhat, newUint64(1681338455), newUint64(600624000)).Error(),
		"mismatching Shanghai fork timestamp in database (have timestamp 1681338455, want timestamp 600624000, rewindto timestamp 600623999)")

	require.Equal(t, newTimestampCompatError(errWhat, newUint64(0), newUint64(1681338455)).Error(),
		"mismatching Shanghai fork timestamp in database (have timestamp 0, want timestamp 1681338455, rewindto timestamp 0)")
}

// TestIsDragon8FixSpicyActivation pins COR-257: Spicy's dragon8FixTime is the
// table epoch (1717582793), but the chain kept the legacy schedule until block
// 14,670,432 at 1717585240. The times are golden literals read from Spicy's
// headers and Tokenomics deposits, not read back from any config.
func TestIsDragon8FixSpicyActivation(t *testing.T) {
	check := func(t *testing.T, c *ChainConfig, ts uint64, want bool) {
		t.Helper()
		if got := c.IsDragon8Fix(ts); got != want {
			t.Errorf("chain %v: IsDragon8Fix(%d) = %v, want %v", c.ChainID, ts, got, want)
		}
		if got := c.Rules(big.NewInt(0), false, ts).Dragon8Fix; got != want {
			t.Errorf("chain %v: Rules(%d).Dragon8Fix = %v, want %v", c.ChainID, ts, got, want)
		}
	}

	spicy := &ChainConfig{ChainID: big.NewInt(88882), Dragon8Time: newUint64(1714381800), Dragon8FixTime: newUint64(1717582793), Dragon8FixActivation: newUint64(1717585240)}
	for ts, want := range map[uint64]bool{
		1717582792: false,
		1717582793: false, // dragon8FixTime: the table epoch, not the activation
		1717582794: false, // block 14,670,010, which still ran legacy Dragon8
		1717585236: false, // block 14,670,431, the last legacy block
		1717585240: true,  // block 14,670,432, the first Dragon8Fix block
		1749118795: true,
	} {
		check(t, spicy, ts, want)
	}

	mainnet := &ChainConfig{ChainID: big.NewInt(88888), Dragon8FixTime: newUint64(1718611200)}
	check(t, mainnet, 1718611199, false)
	check(t, mainnet, 1718611200, true)

	// The activation comes from the config alone: the chain ID plays no part, and
	// without dragon8FixActivation the table activates at dragon8FixTime.
	noActivation := *spicy
	noActivation.Dragon8FixActivation = nil
	check(t, &noActivation, 1717582792, false)
	check(t, &noActivation, 1717582793, true)
	check(t, &noActivation, 1717585236, true)

	otherChain := *spicy
	otherChain.ChainID = big.NewInt(88888)
	check(t, &otherChain, 1717585236, false)
	check(t, &otherChain, 1717585240, true)
}

// TestDragon8FixActivationValidation: an activation needs an epoch and cannot
// precede it, so a typo in the genesis cannot silently move the table's epoch.
func TestDragon8FixActivationValidation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fix, activ *uint64
		wantErr    bool
	}{
		{"unset", newUint64(1717582793), nil, false},
		{"after epoch", newUint64(1717582793), newUint64(1717585240), false},
		{"at epoch", newUint64(1717582793), newUint64(1717582793), false},
		{"without dragon8FixTime", nil, newUint64(1717585240), true},
		{"before epoch", newUint64(1717585240), newUint64(1717582793), true},
	} {
		c := &ChainConfig{Dragon8FixTime: tc.fix, Dragon8FixActivation: tc.activ}
		if err := c.CheckConfigForkOrder(); (err != nil) != tc.wantErr {
			t.Errorf("%s: CheckConfigForkOrder() = %v, wantErr %v", tc.name, err, tc.wantErr)
		}
	}
}
