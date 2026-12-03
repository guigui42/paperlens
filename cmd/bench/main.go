// Command bench measures AI search latency, memory and cleanup on the synthetic
// demo archive with real Copilot inference. It is a measurement tool for
// comparing runtime topologies, not part of the served application.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/guigui42/paperlens/internal/demo"
	"github.com/guigui42/paperlens/internal/paperless"
	"github.com/guigui42/paperlens/internal/search"
)

// benchAgent is the subset of copilot.Agent shared by every compared version.
type benchAgent interface {
	search.Agent
	Prepare() error
	Warm(context.Context) error
	Close() error
}

// queries are synthetic and answered by the fictional demo archive.
var queries = []struct {
	q    string
	want int
}{
	{"latest home insurance certificate", 1},
	{"electricity bill september", 3},
	{"washing machine guarantee", 4},
	{"car insurance renewal", 5},
	{"rent receipt october", 6},
	{"fibre internet invoice", 7},
	{"bike purchase", 8},
	{"water bill", 10},
	{"heat pump service report", 11},
	{"income tax notice 2024", 13},
}

type record struct {
	Label     string  `json:"label"`
	Phase     string  `json:"phase"`
	Query     int     `json:"query"`
	TotalMS   int64   `json:"total_ms"`
	Mode      string  `json:"mode"`
	Notice    string  `json:"notice,omitempty"`
	Err       string  `json:"error,omitempty"`
	Top       int     `json:"top"`
	Correct   bool    `json:"correct"`
	Inference bool    `json:"inference"`
	Calls     int     `json:"model_calls"`
	Credits   float64 `json:"credits"`
	Cancelled bool    `json:"cancelled,omitempty"`
}

// timings keeps the copilot/search timing logs as JSON objects.
type timings struct {
	mu   sync.Mutex
	rows []map[string]any
}

func (t *timings) Enabled(context.Context, slog.Level) bool { return true }
func (t *timings) WithAttrs([]slog.Attr) slog.Handler       { return t }
func (t *timings) WithGroup(string) slog.Handler            { return t }
func (t *timings) Handle(_ context.Context, r slog.Record) error {
	row := map[string]any{"msg": r.Message, "level": r.Level.String()}
	r.Attrs(func(a slog.Attr) bool { row[a.Key] = a.Value.Any(); return true })
	t.mu.Lock()
	t.rows = append(t.rows, row)
	t.mu.Unlock()
	return nil
}

type sampler struct {
	maxMem, maxPids atomic.Int64
	stop, done      chan struct{}
}

func readInt(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return -1
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n
}

func startSampler() *sampler {
	s := &sampler{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			if m := readInt("/sys/fs/cgroup/memory.current"); m > s.maxMem.Load() {
				s.maxMem.Store(m)
			}
			if p := readInt("/sys/fs/cgroup/pids.current"); p > s.maxPids.Load() {
				s.maxPids.Store(p)
			}
			select {
			case <-s.stop:
				return
			case <-tick.C:
			}
		}
	}()
	return s
}

func (s *sampler) reset() { s.maxMem.Store(0); s.maxPids.Store(0) }

func memStat() map[string]int64 {
	out := map[string]int64{}
	f, err := os.Open("/sys/fs/cgroup/memory.stat")
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), " ")
		if ok && slices.Contains([]string{"anon", "file", "shmem", "kernel"}, k) {
			out[k], _ = strconv.ParseInt(v, 10, 64)
		}
	}
	return out
}

func dirSize(root string) int64 {
	var n int64
	filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

// leftovers lists runtime-root entries that should not survive a search.
func leftovers(root string) []string {
	var out []string
	locks := filepath.Join("home", "session-state", ".session-operation-locks")
	filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || path == root {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		switch {
		case strings.HasPrefix(rel, "search-"):
			out = append(out, rel)
			return filepath.SkipDir
		case strings.HasPrefix(rel, filepath.Join("home", "session-state")+string(filepath.Separator)) && !strings.HasPrefix(rel, locks):
			out = append(out, rel)
			return filepath.SkipDir
		}
		return nil
	})
	return out
}

func percentile(v []int64, p float64) int64 {
	if len(v) == 0 {
		return 0
	}
	s := slices.Clone(v)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[int(float64(len(s)-1)*p+0.5)]
}

func token() string {
	if path := os.Getenv("COPILOT_GITHUB_TOKEN_FILE"); path != "" {
		if b, err := os.ReadFile(path); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return os.Getenv("COPILOT_GITHUB_TOKEN")
}

func main() {
	label := flag.String("label", "unknown", "variant label")
	rounds := flag.Int("rounds", 1, "passes over the query set")
	workers := flag.Int("c", 1, "concurrent searches")
	cancelEvery := flag.Int("cancel-every", 0, "cancel every Nth search after cancel-after")
	cancelAfter := flag.Duration("cancel-after", 1500*time.Millisecond, "delay before a cancelled search is cancelled")
	out := flag.String("out", "", "append JSON lines to this file")
	flag.Parse()
	logs := &timings{}
	slog.SetDefault(slog.New(logs))
	root := os.Getenv("PAPERLENS_RUNTIME_DIR")
	model, effort := os.Getenv("COPILOT_MODEL"), os.Getenv("COPILOT_REASONING_EFFORT")
	agent, err := newAgent(token(), model, effort, root, *label)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err = agent.Prepare(); err != nil {
		fmt.Fprintln(os.Stderr, "prepare:", err)
		os.Exit(1)
	}
	mem := startSampler()
	summary := map[string]any{"label": *label, "model": model, "effort": effort, "workers": *workers, "rounds": *rounds, "cancel_every": *cancelEvery}
	summary["mem_start"] = readInt("/sys/fs/cgroup/memory.current")
	ctx := context.Background()
	mark := time.Now()
	warm, cancel := context.WithTimeout(ctx, 2*time.Minute)
	err = agent.Warm(warm)
	cancel()
	summary["warm_ms"], summary["warm_error"] = time.Since(mark).Milliseconds(), fmt.Sprint(err)
	time.Sleep(time.Second)
	summary["mem_after_warm"], summary["peak_warm"] = readInt("/sys/fs/cgroup/memory.current"), mem.maxMem.Load()
	fds, _ := os.ReadDir("/proc/self/fd")
	threads, _ := os.ReadDir("/proc/self/task")
	summary["fds_after_warm"], summary["threads_after_warm"] = len(fds), len(threads)
	summary["runtime_bytes_after_warm"] = dirSize(root)
	engine := &search.Engine{API: demo.New(), Agent: agent, Limits: search.Limits{Searches: 6, Candidates: 40, Excerpts: 6, Characters: 2500}}
	var mu sync.Mutex
	var records []record
	runOne := func(phase string, i int, cancelIt bool) {
		qi := i % len(queries)
		c, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		if cancelIt {
			time.AfterFunc(*cancelAfter, cancel)
		}
		start := time.Now()
		o, err := engine.Run(c, queries[qi].q, paperless.Filters{}, false, nil)
		// Only a search the timer actually interrupted counts as cancelled.
		cancelled := cancelIt && err != nil && errors.Is(c.Err(), context.Canceled)
		r := record{Label: *label, Phase: phase, Query: qi, TotalMS: time.Since(start).Milliseconds(), Mode: o.Mode, Notice: o.Notice,
			Inference: o.Usage.Inference, Calls: o.Usage.Calls, Credits: o.Usage.Credits(), Cancelled: cancelled}
		if err != nil {
			r.Err = err.Error()
		}
		if len(o.Results) > 0 {
			r.Top = o.Results[0].Document.ID
			r.Correct = r.Top == queries[qi].want
		}
		mu.Lock()
		records = append(records, r)
		mu.Unlock()
	}
	mem.reset()
	runOne("cold", 0, false)
	summary["peak_first_search"] = mem.maxMem.Load()
	mem.reset()
	total := *rounds * len(queries)
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < *workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1))
				if i > total {
					return
				}
				runOne("steady", i, *cancelEvery > 0 && i%*cancelEvery == 0)
			}
		}()
	}
	wg.Wait()
	summary["peak_steady"], summary["pids_peak_steady"] = mem.maxMem.Load(), mem.maxPids.Load()
	time.Sleep(2 * time.Second)
	summary["mem_end"], summary["mem_stat_end"] = readInt("/sys/fs/cgroup/memory.current"), memStat()
	fds, _ = os.ReadDir("/proc/self/fd")
	threads, _ = os.ReadDir("/proc/self/task")
	summary["fds_end"], summary["threads_end"] = len(fds), len(threads)
	summary["memory_peak_cgroup"] = readInt("/sys/fs/cgroup/memory.peak")
	summary["leftovers"] = leftovers(root)
	summary["runtime_bytes_end"] = dirSize(root)
	var lat []int64
	var ok, fallback, failed, correct, inference, cancelled int
	var credits float64
	for _, r := range records {
		if r.Phase != "steady" {
			continue
		}
		credits += r.Credits
		if r.Inference {
			inference++
		}
		switch {
		case r.Cancelled:
			cancelled++
		case r.Err != "":
			failed++
		case r.Mode == "Evidence-ranked search":
			ok++
			lat = append(lat, r.TotalMS)
			if r.Correct {
				correct++
			}
		default:
			fallback++
		}
	}
	summary["ranked"], summary["fallback"], summary["failed"], summary["correct"], summary["inference"], summary["cancelled"] = ok, fallback, failed, correct, inference, cancelled
	summary["p50_ms"], summary["p95_ms"], summary["credits"] = percentile(lat, 0.5), percentile(lat, 0.95), credits
	for _, r := range records {
		if r.Phase == "cold" {
			summary["cold_ms"], summary["cold_mode"], summary["cold_notice"] = r.TotalMS, r.Mode, r.Notice
		}
	}
	stages := map[string][]int64{}
	var warnings []string
	logs.mu.Lock()
	for _, row := range logs.rows {
		if row["level"] != "INFO" {
			w := fmt.Sprint(row["msg"])
			for _, k := range []string{"stage", "error"} {
				if v, ok := row[k]; ok {
					w += fmt.Sprintf(" %s=%v", k, v)
				}
			}
			if !slices.Contains(warnings, w) {
				warnings = append(warnings, w)
			}
		}
		if row["msg"] != "copilot timing" || row["ranked"] != true || row["failed"] == true {
			continue
		}
		for _, k := range []string{"start_ms", "models_ms", "session_ms", "inference_ms", "cleanup_ms"} {
			if v, ok := row[k].(int64); ok {
				stages[k] = append(stages[k], v)
			}
		}
	}
	logs.mu.Unlock()
	for k, v := range stages {
		summary[k+"_p50"], summary[k+"_p95"] = percentile(v, 0.5), percentile(v, 0.95)
	}
	summary["warnings"] = warnings
	summary["close_error"] = fmt.Sprint(agent.Close())
	close(mem.stop)
	<-mem.done
	b, _ := json.Marshal(summary)
	fmt.Println(string(b))
	if *out != "" {
		if f, err := os.OpenFile(*out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); err == nil {
			enc := json.NewEncoder(f)
			for _, r := range records {
				enc.Encode(r)
			}
			f.Write(append(b, '\n'))
			f.Close()
		}
	}
}
