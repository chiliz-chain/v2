//go:build ignore

// gen_legacy_window fetches every legacy Dragon8 block on Spicy (13,614,088-14,670,431)
// and writes the chain's own inflationPct for each one to
// testdata/dragon8_legacy_window.bin.gz, which TestDragon8LegacyWholeWindow checks
// getInflationPct against (COR-317).
//
//	go run gen_legacy_window.go --rpc https://spicy-rpc.chiliz.com
//
// Format, gzipped: per block in order, the timestamp delta from the previous block
// (uvarint; the first block's is from spicyDragon8Time), then the second difference
// of inflationPct/1024 (zigzag varint), i.e. the change in its per-block change. The
// first block's previous value and previous change are both zero.
//
// It also checks that each deposit's value re-derives exactly from its inflationPct,
// so the file only ever holds values the chain verifiably minted with.
package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	firstBlock  = 13614088
	lastBlock   = 14670431
	dragon8Time = 1714381800
	tokenomics  = "0x0000000000000000000000000000000000007006"
	depositSel  = "0x0efe6a8b" // deposit(address,uint256,uint256)
	floatStep   = 1024
)

type entry struct {
	time uint64
	pct  *big.Int
}

func main() {
	rpc := flag.String("rpc", "https://spicy-rpc.chiliz.com", "Spicy JSON-RPC endpoint")
	out := flag.String("out", "testdata/dragon8_legacy_window.bin.gz", "output file")
	cache := flag.String("cache", "", "optional TSV of number/time/pct: read if present, written after a fetch")
	workers := flag.Int("workers", 8, "concurrent requests")
	batch := flag.Int("batch", 50, "blocks per batched request")
	flag.Parse()

	entries, err := readCache(*cache)
	if err != nil {
		log.Fatal(err)
	}
	if entries == nil {
		entries = fetch(*rpc, *workers, *batch)
		if err := writeCache(*cache, entries); err != nil {
			log.Fatal(err)
		}
	}
	if err := encode(*out, entries); err != nil {
		log.Fatal(err)
	}
}

func fetch(rpc string, workers, batch int) []entry {
	entries := make([]entry, lastBlock-firstBlock+1)
	jobs := make(chan uint64)
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		done int
	)
	start := time.Now()
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for from := range jobs {
				to := min(from+uint64(batch)-1, lastBlock)
				for attempt := 0; ; attempt++ {
					err := fetchRange(rpc, from, to, entries)
					if err == nil {
						break
					}
					if attempt == 10 {
						log.Fatalf("blocks %d-%d: %v", from, to, err)
					}
					time.Sleep(time.Duration(attempt+1) * time.Second)
				}
				mu.Lock()
				done += int(to - from + 1)
				if done%50000 < batch {
					log.Printf("%d/%d blocks (%s)", done, len(entries), time.Since(start).Round(time.Second))
				}
				mu.Unlock()
			}
		}()
	}
	for from := uint64(firstBlock); from <= lastBlock; from += uint64(batch) {
		jobs <- from
	}
	close(jobs)
	wg.Wait()
	return entries
}

type rpcBlock struct {
	Number       string `json:"number"`
	Timestamp    string `json:"timestamp"`
	Transactions []struct {
		To    *string `json:"to"`
		Input string  `json:"input"`
		Value string  `json:"value"`
	} `json:"transactions"`
}

func fetchRange(rpc string, from, to uint64, entries []entry) error {
	var req []map[string]any
	for n := from; n <= to; n++ {
		req = append(req, map[string]any{"jsonrpc": "2.0", "id": n, "method": "eth_getBlockByNumber",
			"params": []any{"0x" + strconv.FormatUint(n, 16), true}})
	}
	body, _ := json.Marshal(req)
	resp, err := http.Post(rpc, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var res []struct {
		ID     uint64          `json:"id"`
		Result *rpcBlock       `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("decode: %v: %.200s", err, raw)
	}
	if len(res) != int(to-from+1) {
		return fmt.Errorf("got %d results, want %d", len(res), to-from+1)
	}
	for _, r := range res {
		if r.Result == nil {
			return fmt.Errorf("block %d: %s", r.ID, r.Error)
		}
		e, err := parse(r.ID, r.Result)
		if err != nil {
			log.Fatal(err) // a chain-data problem, not a transient one
		}
		entries[r.ID-firstBlock] = e
	}
	return nil
}

func parse(number uint64, b *rpcBlock) (entry, error) {
	if n, _ := strconv.ParseUint(strings.TrimPrefix(b.Number, "0x"), 16, 64); n != number {
		return entry{}, fmt.Errorf("asked for block %d, got %s", number, b.Number)
	}
	ts, err := strconv.ParseUint(strings.TrimPrefix(b.Timestamp, "0x"), 16, 64)
	if err != nil {
		return entry{}, fmt.Errorf("block %d: timestamp %q: %v", number, b.Timestamp, err)
	}
	var found *entry
	for _, tx := range b.Transactions {
		if tx.To == nil || !strings.EqualFold(*tx.To, tokenomics) || !strings.HasPrefix(tx.Input, depositSel) {
			continue
		}
		if found != nil {
			return entry{}, fmt.Errorf("block %d: two Tokenomics deposits", number)
		}
		data, err := hex.DecodeString(strings.TrimPrefix(tx.Input, "0x"))
		if err != nil || len(data) != 4+3*32 {
			return entry{}, fmt.Errorf("block %d: malformed deposit calldata %q", number, tx.Input)
		}
		newTotalSupply := new(big.Int).SetBytes(data[4+32 : 4+64])
		pct := new(big.Int).SetBytes(data[4+64:])
		value, ok := new(big.Int).SetString(strings.TrimPrefix(tx.Value, "0x"), 16)
		if !ok {
			return entry{}, fmt.Errorf("block %d: value %q", number, tx.Value)
		}
		// The integer half of the legacy mint, as legacySupplyForBlock computes it.
		amount := new(big.Int).Mul(new(big.Int).Sub(newTotalSupply, value), pct)
		amount.Div(amount, big.NewInt(1e18))
		amount.Div(amount, big.NewInt(100))
		amount.Div(amount, big.NewInt(10_512_000))
		if amount.Cmp(value) != 0 {
			return entry{}, fmt.Errorf("block %d: inflationPct %s re-derives a mint of %s, chain minted %s", number, pct, amount, value)
		}
		if new(big.Int).Rem(pct, big.NewInt(floatStep)).Sign() != 0 {
			return entry{}, fmt.Errorf("block %d: inflationPct %s is not a multiple of %d", number, pct, floatStep)
		}
		found = &entry{time: ts, pct: pct}
	}
	if found == nil {
		return entry{}, fmt.Errorf("block %d: no Tokenomics deposit", number)
	}
	return *found, nil
}

func encode(path string, entries []entry) error {
	var (
		buf       bytes.Buffer
		tmp       [binary.MaxVarintLen64]byte
		prevTime  = uint64(dragon8Time)
		prevSteps int64
		prevDelta int64
	)
	for i, e := range entries {
		if e.pct == nil {
			return fmt.Errorf("block %d missing", firstBlock+i)
		}
		if e.time < prevTime {
			return fmt.Errorf("block %d: time %d before %d", firstBlock+i, e.time, prevTime)
		}
		if !e.pct.IsInt64() {
			return fmt.Errorf("block %d: inflationPct %s overflows int64", firstBlock+i, e.pct)
		}
		steps := e.pct.Int64() / floatStep
		delta := steps - prevSteps
		buf.Write(tmp[:binary.PutUvarint(tmp[:], e.time-prevTime)])
		buf.Write(tmp[:binary.PutVarint(tmp[:], delta-prevDelta)])
		prevTime, prevSteps, prevDelta = e.time, steps, delta
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	zw, _ := gzip.NewWriterLevel(f, gzip.BestCompression)
	if _, err := zw.Write(buf.Bytes()); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	st, _ := os.Stat(path)
	log.Printf("wrote %d blocks to %s: %d bytes raw, %d gzipped", len(entries), path, buf.Len(), st.Size())
	return nil
}

func readCache(path string) ([]entry, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	defer f.Close()
	var entries []entry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var (
			n, ts uint64
			pct   string
		)
		if _, err := fmt.Sscanf(sc.Text(), "%d\t%d\t%s", &n, &ts, &pct); err != nil {
			return nil, err
		}
		p, ok := new(big.Int).SetString(pct, 10)
		if !ok || n != firstBlock+uint64(len(entries)) {
			return nil, fmt.Errorf("cache line %q", sc.Text())
		}
		entries = append(entries, entry{time: ts, pct: p})
	}
	return entries, sc.Err()
}

func writeCache(path string, entries []entry) error {
	if path == "" {
		return nil
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	for i, e := range entries {
		fmt.Fprintf(w, "%d\t%d\t%s\n", firstBlock+i, e.time, e.pct)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	return f.Close()
}
