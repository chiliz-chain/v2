package parlia

// This file exposes the few pieces of Parlia that offline whole-block replay
// (internal/replay, cmd/replaycheck --full, COR-313) needs and that have no
// public surface: seeding a snapshot without a datadir, moving one in and out of
// a fixture, running Finalize without a signing key, and naming the system call
// a mismatching transaction makes. None of it is reached from import or sealing,
// except SystemTxMismatchError: applyTransaction returns it on every import
// mismatch, so its Error() text is import's log line.

import (
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/systemcontract"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/systemcontracts"
	"github.com/ethereum/go-ethereum/core/types"
)

// Snake8TurnLength is the turn length Snake8 forces whenever it is active.
const Snake8TurnLength = snake8TurnLength

// SystemTxMismatchError is what Finalize returns when a block's system transaction
// is not the one this build generates. It carries both transactions so a replay
// can show them side by side; Error() is byte-identical to the string import has
// always logged, which TestSystemTxMismatchErrorString pins.
type SystemTxMismatchError struct {
	Expected     *types.Transaction // what this build generated, unsigned
	ExpectedHash common.Hash        // signer hash of Expected, the value compared
	Got          *types.Transaction // the transaction the block carries
}

func (e *SystemTxMismatchError) Error() string {
	return fmt.Sprintf("expected tx hash %v, nonce %d, to %s, value %s, gas %d, gasPrice %s, data %s\ngot tx hash %v, nonce %d, to %s, value %s, gas %d, gasPrice %s, data %s",
		e.ExpectedHash.String(),
		e.Expected.Nonce(),
		e.Expected.To().String(),
		e.Expected.Value().String(),
		e.Expected.Gas(),
		e.Expected.GasPrice().String(),
		hex.EncodeToString(e.Expected.Data()),
		e.Got.Hash().Hex(),
		e.Got.Nonce(),
		e.Got.To().String(),
		e.Got.Value().String(),
		e.Got.Gas(),
		e.Got.GasPrice().String(),
		hex.EncodeToString(e.Got.Data()),
	)
}

// EpochValidators returns the validator set an epoch header announces.
func (p *Parlia) EpochValidators(header *types.Header) ([]common.Address, error) {
	validators, _, err := parseValidators(header, p.chainConfig, p.config.Epoch)
	return validators, err
}

// SeedCheckpointSnapshot plants a snapshot at `at` whose validator set is the one
// epochHeader announces, the way the trusted-checkpoint branch of snapshot() does
// when a node has no snapshot to start from. Recents start empty, so the caller
// must place `at` after the validator switch of epochHeader's epoch and then walk
// at least one Recents window of headers (WarmSnapshot) before relying on it.
func (p *Parlia) SeedCheckpointSnapshot(epochHeader, at *types.Header, isSnake8Fork bool) error {
	validators, voteAddrs, err := parseValidators(epochHeader, p.chainConfig, p.config.Epoch)
	if err != nil {
		return err
	}
	snap := newSnapshot(p.config, p.signatures, at.Number.Uint64(), at.Hash(), validators, voteAddrs, p.ethAPI, isSnake8Fork)
	turnLength, err := parseTurnLength(epochHeader, p.chainConfig, p.config.Epoch)
	if err != nil {
		return err
	}
	if turnLength != nil {
		snap.TurnLength = *turnLength
	}
	if isSnake8Fork {
		snap.TurnLength = snake8TurnLength
	}
	p.recentSnaps.Add(snap.Hash, snap)
	return nil
}

// WarmSnapshot computes the snapshot at header's parent exactly as verifying
// header during import would (same isSnake8Fork view), leaving it cached.
// Calling it for consecutive headers reproduces import's snapshot sequence.
func (p *Parlia) WarmSnapshot(chain consensus.ChainHeaderReader, header *types.Header) error {
	_, err := p.snapshot(chain, header.Number.Uint64()-1, header.ParentHash, nil, p.isSnake8Enabled(chain, header), nil)
	return err
}

// ExportSnapshot serialises the cached snapshot at hash exactly as store() would
// write it to disk (FrequencyRLP stripped, COR-174).
func (p *Parlia) ExportSnapshot(hash common.Hash) ([]byte, error) {
	snap, ok := p.recentSnaps.Get(hash)
	if !ok {
		return nil, fmt.Errorf("no snapshot cached for %s", hash)
	}
	return snap.persistedBlob()
}

// ImportSnapshot caches a snapshot produced by ExportSnapshot as the snapshot at
// header's parent, normalised exactly as loadSnapshot normalises an on-disk
// checkpoint — including IsSnake8Fork, which is taken from the same view
// WarmSnapshot uses for header, never from the blob.
func (p *Parlia) ImportSnapshot(chain consensus.ChainHeaderReader, header *types.Header, blob []byte) error {
	snap := new(Snapshot)
	if err := json.Unmarshal(blob, snap); err != nil {
		return err
	}
	if snap.Hash != header.ParentHash {
		return fmt.Errorf("snapshot is of %s, not of the parent %s", snap.Hash, header.ParentHash)
	}
	snap.normaliseLoaded(p.config, p.signatures, p.ethAPI, p.isSnake8Enabled(chain, header))
	p.recentSnaps.Add(snap.Hash, snap)
	return nil
}

// FinalizeUnsigned runs the block-assembly half of Finalize — every system
// transaction this build would generate for header, applied to state — without
// comparing against a received block and without a signing key. Replay uses it to
// show what this build would have produced after a mismatch; it is never a verdict.
func (p *Parlia) FinalizeUnsigned(chain consensus.ChainHeaderReader, header *types.Header, state *state.StateDB,
	body *types.Body, receipts []*types.Receipt) (*types.Block, []*types.Receipt, error) {
	return p.finalizeAndAssemble(chain, header, state, body, receipts, nil, systemTxPacking)
}

// SystemCallArg is one decoded argument of a system call.
type SystemCallArg struct {
	Name  string
	Value interface{}
}

// DecodeSystemCall names the system-contract method data calls on `to` and
// decodes its arguments with the ABI this build packs it with. ok is false when
// the selector is unknown for that destination; callers then show raw hex. A
// bare value transfer (no data) decodes as method "" with ok true.
func (p *Parlia) DecodeSystemCall(to common.Address, data []byte) (method string, args []SystemCallArg, ok bool) {
	if len(data) == 0 {
		return "", nil, true
	}
	if len(data) < 4 {
		return "", nil, false
	}
	var candidates []abi.ABI
	switch to {
	case systemcontract.TokenomicsContractAddress:
		candidates = []abi.ABI{p.tokenomicsABI}
	case common.HexToAddress(systemcontracts.ValidatorContract):
		candidates = []abi.ABI{p.validatorSetABI, p.validatorSetABIBeforeLuban}
	case common.HexToAddress(systemcontracts.SlashContract):
		candidates = []abi.ABI{p.slashABI}
	default:
		candidates = []abi.ABI{p.tokenomicsABI, p.validatorSetABI, p.validatorSetABIBeforeLuban, p.slashABI}
	}
	for _, a := range candidates {
		m, err := a.MethodById(data[:4])
		if err != nil {
			continue
		}
		values, err := m.Inputs.Unpack(data[4:])
		if err != nil {
			continue
		}
		for i, v := range values {
			name := m.Inputs[i].Name
			if name == "" {
				name = fmt.Sprintf("arg%d", i)
			}
			args = append(args, SystemCallArg{Name: name, Value: v})
		}
		return m.Name, args, true
	}
	return "", nil, false
}
