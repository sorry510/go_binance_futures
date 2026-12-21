// Included only by scripts/bench-adaptive.py. Keep both builds on the
// same inputs, including the exact order of resolution requests.
package backtest

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime/pprof"
	"strconv"
	"testing"
	"time"

	"github.com/beego/beego/v2/client/orm"
	"go_binance_futures/models"
	hm "go_binance_futures/service/historicalmarket"
	"go_binance_futures/service/strategy"
)

type replayStep struct {
	Start, End int64
	Bars       []hm.Kline
	Rows       []hm.PublicDataTrade
	Evidence   hm.ResolutionEvidence
}

type resolutionTape struct {
	hm.ResolutionProvider
	save       *gob.Encoder
	decoder    *gob.Decoder
	block      []replayStep
	index      int
	done       bool
	refillTime time.Duration
}

func (p *resolutionTape) Close() error {
	if p.ResolutionProvider != nil {
		return p.ResolutionProvider.Close()
	}
	return nil
}

func (p *resolutionTape) Stats() hm.ResolutionStats {
	if p.ResolutionProvider != nil {
		return p.ResolutionProvider.Stats()
	}
	return hm.ResolutionStats{}
}

// Bound the decoded working set on multi-year replays. Pause the engine
// timer only for input preparation, never for matching or inspecting rows.
func (p *resolutionTape) refill() error {
	start := time.Now()
	defer func() { p.refillTime += time.Since(start) }()
	clear(p.block)
	p.block = p.block[:0]
	p.index = 0
	for n := 0; n < 65536 && len(p.block) < 2048 && !p.done; {
		var q replayStep
		if err := p.decoder.Decode(&q); err != nil {
			if err == io.EOF {
				p.done = true
				break
			}
			return err
		}
		p.block = append(p.block, q)
		n += len(q.Rows) + len(q.Bars)
	}
	return nil
}

func (p *resolutionTape) next(a, b int64, trades bool) (replayStep, error) {
	if p.index == len(p.block) && !p.done {
		if err := p.refill(); err != nil {
			return replayStep{}, err
		}
	}
	if p.index >= len(p.block) {
		return replayStep{}, fmt.Errorf("unrecorded request %d..%d", a, b)
	}
	q := p.block[p.index]
	p.index++
	if q.Start != a || q.End != b || trades != (q.Evidence.Resolution == "trades") {
		return replayStep{}, fmt.Errorf("request changed: got %d..%d trades=%t, recorded %d..%d %s", a, b, trades, q.Start, q.End, q.Evidence.Resolution)
	}
	return q, nil
}

func (p *resolutionTape) SecondBars(ctx context.Context, m, s string, a, b int64) ([]hm.Kline, hm.ResolutionEvidence, error) {
	if p.decoder != nil {
		q, e := p.next(a, b, false)
		return q.Bars, q.Evidence, e
	}
	x, v, e := p.ResolutionProvider.SecondBars(ctx, m, s, a, b)
	if e == nil && p.save != nil {
		e = p.save.Encode(replayStep{a, b, x, nil, v})
	}
	return x, v, e
}
func (p *resolutionTape) Trades(ctx context.Context, m, s string, a, b int64) ([]hm.PublicDataTrade, hm.ResolutionEvidence, error) {
	if p.decoder != nil {
		q, e := p.next(a, b, true)
		return q.Rows, q.Evidence, e
	}
	x, v, e := p.ResolutionProvider.Trades(ctx, m, s, a, b)
	if e == nil && p.save != nil {
		e = p.save.Encode(replayStep{a, b, nil, x, v})
	}
	return x, v, e
}

func TestAdaptiveTiming(t *testing.T) {
	zip, save, replay := os.Getenv("BT_ZIP"), os.Getenv("BT_RECORD"), os.Getenv("BT_REPLAY")
	if replay != "" && save != "" {
		t.Fatal("choose BT_RECORD or BT_REPLAY")
	}
	if replay == "" {
		if zip == "" {
			t.Fatal("set BT_ZIP or BT_REPLAY")
		}
		orm.RegisterDriver("sqlite3", orm.DRSqlite)
		orm.RegisterModel(new(models.MarketTrade), new(models.MarketKline1s))
		if err := orm.RegisterDataBase("default", "sqlite3", t.TempDir()+"/data.db"); err != nil {
			t.Fatal(err)
		}
		if err := orm.RunSyncdb("default", true, false); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Open(os.Getenv("BT_DATASET"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var d Dataset
	if err = gob.NewDecoder(f).Decode(&d); err != nil {
		t.Fatal(err)
	}
	if d.DataHash != DatasetDataHash(d) || d.DatasetSpecHash != DatasetSpecHash(d) {
		t.Fatal("dataset hash mismatch")
	}
	if os.Getenv("BT_START") != "" || os.Getenv("BT_END") != "" {
		for _, k := range []string{"BT_START", "BT_END"} {
			if v := os.Getenv(k); v != "" {
				at, err := time.Parse(time.DateOnly, v)
				if err != nil {
					t.Fatal(err)
				}
				if k == "BT_START" {
					d.StartTime = at.UnixMilli()
				} else {
					d.EndTime = at.UnixMilli() - 1
				}
			}
		}
		d.DatasetSpecHash = DatasetSpecHash(d)
		d.DataHash = DatasetDataHash(d)
	}
	raw, err := os.ReadFile(os.Getenv("BT_SNAPSHOT"))
	if err != nil {
		t.Fatal(err)
	}
	var pair []json.RawMessage
	if json.Unmarshal(raw, &pair) != nil || len(pair) != 2 {
		t.Fatal("expected [technology, rules]")
	}
	s := StrategySnapshot{TechnologyJSON: string(pair[0]), StrategyJSON: string(pair[1])}
	s.Version = strategy.StrategySnapshotHash(s.TechnologyJSON, s.StrategyJSON)
	t.Log("input", s.Version, d.DataHash, d.StartTime, d.EndTime)
	stops := os.Getenv("BT_STOPS")
	if stops == "" {
		stops = "65"
	}
	for _, k := range stops {
		if k != '6' && k != '5' {
			t.Fatal("BT_STOPS must contain only 6 and 5")
		}
		cfg := RunConfig{InitialEquity: 1000, PositionMode: PositionModeFixedMargin, FixedMarginUSDT: 20, QuantityStepSize: "0.001", PositionSizePct: 1, Leverage: 4, FeeRate: 0.0005, SlippageBps: 5, TakeProfitPct: 8, StopLossPct: float64(k - '0')}
		var p resolutionTape
		var out *bufio.Writer
		if replay != "" {
			input, err := os.Open(replay + string(k))
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			p.decoder = gob.NewDecoder(bufio.NewReaderSize(input, 1<<20))
		}
		if save != "" {
			file, err := os.OpenFile(save+string(k), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			out = bufio.NewWriterSize(file, 1<<20)
			p.save = gob.NewEncoder(out)
		}
		engine := Engine{ResolutionProviderFactory: func() (hm.ResolutionProvider, error) {
			if replay == "" {
				provider, err := hm.NewOfflineBenchmarkProvider(zip)
				if err != nil {
					return nil, err
				}
				// Do not hide optional provider fast paths behind the recorder.
				if save == "" {
					return provider, nil
				}
				p.ResolutionProvider = provider
			}
			return &p, nil
		}}
		if path := os.Getenv("BT_PROFILE"); path != "" {
			if save != "" || replay != "" || len(stops) != 1 {
				t.Fatal("profiling requires a single BT_STOPS value and direct local archives")
			}
			count, err := strconv.Atoi(os.Getenv("BT_PROFILE_RUNS"))
			if err != nil || count < 1 {
				t.Fatal("BT_PROFILE_RUNS must be a positive integer")
			}
			file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if err := pprof.StartCPUProfile(file); err != nil {
				t.Fatal(err)
			}
			defer pprof.StopCPUProfile()
			// Profile engine calls only. Exclude fixture loading and output
			// hashing, and never mix instrumented samples with timings.
			for i := 0; i < count; i++ {
				if _, err := engine.RunWithResolution(context.Background(), d, s, cfg, ResolutionModeAdaptive, nil); err != nil {
					t.Fatal(err)
				}
			}
			t.Log("profile", path, "runs", count)
			return
		}
		start := time.Now()
		r, err := engine.RunWithResolution(context.Background(), d, s, cfg, ResolutionModeAdaptive, nil)
		wall := time.Since(start)
		elapsed := wall - p.refillTime
		if err != nil {
			t.Fatal(err)
		}
		if out != nil {
			if err := out.Flush(); err != nil {
				t.Fatal(err)
			}
		}
		if p.decoder != nil && p.index == len(p.block) && !p.done {
			if err := p.refill(); err != nil {
				t.Fatal(err)
			}
		}
		if p.index != len(p.block) {
			t.Fatal("unconsumed requests")
		}
		t.Log("wall", wall, "input", wall-elapsed, "stats", r.ResolutionStats)
		// Report performance counters separately from result equivalence.
		stats := &r.ResolutionStats
		stats.TradeEnvBuilds = 0
		stats.ArchiveFetchMs, stats.ArchiveDownloadMs, stats.ArchiveParseMs, stats.SparseQueryMs = 0, 0, 0, 0
		stats.ZipScannerOpens, stats.ZipScannerRewinds = 0, 0
		h := sha256.New()
		enc := json.NewEncoder(h)
		n := len(r.Equity)
		for i := range r.Equity {
			if err := enc.Encode(&r.Equity[i]); err != nil {
				t.Fatal(err)
			}
		}
		r.Equity = nil
		if err := enc.Encode(r); err != nil {
			t.Fatal(err)
		}
		t.Logf("sample %c %.3f %d %d %d %s %x", k, float64(elapsed)/1e6, n, len(r.Trades), len(r.Events), r.DataHash, h.Sum(nil))
	}
}
