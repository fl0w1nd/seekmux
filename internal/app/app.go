// Package app is the gateway itself: it holds the live configuration and
// serves the tools, independent of how a call arrives (MCP or the WebUI).
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fl0w1nd/seekmux/internal/config"
	"github.com/fl0w1nd/seekmux/internal/core"
	"github.com/fl0w1nd/seekmux/internal/fetch"
	"github.com/fl0w1nd/seekmux/internal/llm"
	"github.com/fl0w1nd/seekmux/internal/research"
	"github.com/fl0w1nd/seekmux/internal/search"
	"github.com/fl0w1nd/seekmux/internal/social"
	"github.com/fl0w1nd/seekmux/internal/store"
	"github.com/fl0w1nd/seekmux/internal/worker"
)

const configKey = "config"

// Snapshot is an immutable view of the configuration. A call keeps the
// snapshot it started with, so saving the configuration never disturbs calls
// in flight.
type Snapshot struct {
	// Version increases with every configuration change.
	Version int64
	Config  *config.Config
	Client  *http.Client
	policy  map[string]any
}

// Caller identifies who made a tool call, for the request log.
type Caller struct {
	Source  string
	KeyID   int64
	KeyName string
	// Policy is what the calling key changes about its calls.
	Policy store.KeyPolicy
	// IP and UserAgent describe the client the call came from.
	IP        string
	UserAgent string
}

// From returns c with the client address and User-Agent of r.
func (c Caller) From(r *http.Request) Caller {
	c.IP = ClientAddr(r)
	c.UserAgent = r.UserAgent()
	return c
}

const (
	SourceMCP   = "mcp"
	SourceWebUI = "webui"
)

type App struct {
	Store  *store.Store
	Logs   *store.LogWriter
	Limits *core.Limits
	Live   *Registry
	// Workers holds the connections of the workers of the self-hosted
	// fetchers.
	Workers *worker.Hub

	domains  *store.DomainWriter
	usage    *store.UsageWriter
	fetcher  *fetch.Service
	snapshot atomic.Pointer[Snapshot]
	saveMu   sync.Mutex
	// background bounds research tasks, which outlive the request that
	// started them but not the process.
	background context.Context
	stop       context.CancelFunc
	tasks      sync.WaitGroup
	// running holds the cancel function of every research task under way,
	// by task id.
	running sync.Map
	// researching counts the research runs under way by API key id, for the
	// keys that bound them.
	researchMu  sync.Mutex
	researching map[int64]int
}

// New loads the stored configuration, creating the default one on first run.
func New(ctx context.Context, st *store.Store) (*App, error) {
	limits := core.NewLimits()
	a := &App{Store: st, Logs: st.NewLogWriter(), Limits: limits, Live: NewRegistry(), domains: st.NewDomainWriter(), usage: st.NewUsageWriter(), fetcher: fetch.NewService(limits), researching: map[int64]int{}}
	a.fetcher.Observe = func(o fetch.Observation) {
		a.domains.Record(store.DomainSample{
			TS: o.Time.UnixMilli(), Domain: o.Domain, Provider: o.Provider, Outcome: o.Outcome,
			DurationMs: o.Duration.Milliseconds(), Bytes: int64(o.Bytes),
		})
	}
	a.background, a.stop = context.WithCancel(context.Background())
	a.Workers = &worker.Hub{Lookup: a.workerByToken, Settings: a.workerSettings, Addr: ClientAddr}

	cfg := config.Default()
	raw, err := st.Get(ctx, configKey)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		plain, err := st.Unseal(configKey, raw)
		if err != nil {
			return nil, fmt.Errorf("stored configuration is unusable: %w", err)
		}
		if cfg, err = config.FromStored(plain); err != nil {
			return nil, fmt.Errorf("stored configuration is unusable: %w", err)
		}
		// A database from before encryption holds the provider keys in plain
		// text; seal the document and scrub the old copy from the file.
		if !store.Sealed(raw) {
			sealed, err := st.Seal(configKey, plain)
			if err != nil {
				return nil, err
			}
			if err := st.Set(ctx, configKey, sealed); err != nil {
				return nil, err
			}
			st.Compact()
		}
	}
	a.install(cfg)
	st.RecoverTasks(ctx)
	return a, nil
}

// workerByToken returns the id of the worker a token belongs to. A worker
// that is switched off may connect, so that the console shows it, but is
// handed no fetch.
func (a *App) workerByToken(token string) (string, bool) {
	s := a.Snapshot()
	if s == nil {
		return "", false
	}
	_, w, ok := s.Config.WorkerByToken(token)
	if !ok {
		return "", false
	}
	return w.ID, true
}

// workerSettings returns the settings the worker with the given id is sent.
// One that is switched off is not to open its browser: it gets no request.
func (a *App) workerSettings(id string) worker.Settings {
	if s := a.Snapshot(); s != nil {
		for _, f := range s.Config.Fetchers {
			for _, w := range f.Workers {
				if w.ID == id {
					return worker.Settings{Profile: w.Profile, AutoStart: w.AutoStart && w.Enabled}
				}
			}
		}
	}
	return worker.Settings{}
}

// Close stops background research and flushes the logs.
func (a *App) Close() {
	a.Workers.Close()
	a.stop()
	a.Live.Close()
	a.tasks.Wait()
	a.Logs.Close()
	a.domains.Close()
	a.usage.Close()
}

func (a *App) Snapshot() *Snapshot { return a.snapshot.Load() }

// Override replaces parts of the configuration for a single call. The
// console uses it to try a model, a budget or a provider's parameters before
// saving them; tool calls over MCP never carry one.
type Override struct {
	TraceAttrs map[string]any
	// ExtractModel answers fetch prompts on its own, in place of the
	// extract chain.
	ExtractModel string
	// ResearchModel runs the research agent.
	ResearchModel string
	// Research replaces the limits of a research run.
	Research ResearchOverride
	// Route replaces the parameters of one provider of the tool called.
	Route *RouteOverride
	// Pin leaves this provider alone to serve the call, for a tool that
	// takes no engine argument.
	Pin string
	// NoCache makes fetch read the page anew and keep it out of the cache.
	NoCache bool
}

// ResearchOverride holds the research settings a run may replace; a zero
// field keeps what is configured.
type ResearchOverride struct {
	Reading            string `json:"reading"`
	MaxSteps           int    `json:"max_steps"`
	MaxDurationSeconds int    `json:"max_duration_seconds"`
	MaxTokens          int64  `json:"max_tokens"`
	MaxContextTokens   int64  `json:"max_context_tokens"`
	// Quick cuts the run to a third of its steps, time and tokens, for a
	// question a few pages can answer.
	Quick bool `json:"quick"`
}

// RouteOverride holds a route's parameters as they should be for one call.
type RouteOverride struct {
	Provider  string         `json:"provider"`
	Options   map[string]any `json:"options"`
	ExtraBody map[string]any `json:"extra_body"`
}

// The ceilings of an overridden research budget: a run is bounded even when
// a number is mistyped. The floors are what a quick run keeps of a budget
// that is small already.
const (
	maxResearchSteps    = 200
	maxResearchDuration = 3600

	quickResearchSteps    = 4
	quickResearchDuration = 60
	quickResearchTokens   = 100000
)

func (o ResearchOverride) apply(r *config.Research) error {
	switch {
	case o.Reading != "" && o.Reading != config.ReadingRaw && o.Reading != config.ReadingExtract:
		return fmt.Errorf("reading must be %q or %q", config.ReadingRaw, config.ReadingExtract)
	case o.MaxSteps < 0 || o.MaxSteps > maxResearchSteps:
		return fmt.Errorf("max_steps must be between 1 and %d", maxResearchSteps)
	case o.MaxDurationSeconds < 0 || o.MaxDurationSeconds > maxResearchDuration:
		return fmt.Errorf("max_duration_seconds must be between 1 and %d", maxResearchDuration)
	case o.MaxTokens < 0 || o.MaxContextTokens < 0:
		return fmt.Errorf("token limits must be positive")
	}
	if o.Reading != "" {
		r.Reading = o.Reading
	}
	if o.MaxSteps > 0 {
		r.MaxSteps = o.MaxSteps
	}
	if o.MaxDurationSeconds > 0 {
		r.MaxDurationSeconds = o.MaxDurationSeconds
	}
	if o.MaxTokens > 0 {
		r.MaxTokens = o.MaxTokens
	}
	if o.MaxContextTokens > 0 {
		r.MaxContextTokens = o.MaxContextTokens
	}
	if o.Quick {
		r.MaxSteps = min(r.MaxSteps, max(r.MaxSteps/3, quickResearchSteps))
		r.MaxDurationSeconds = min(r.MaxDurationSeconds, max(r.MaxDurationSeconds/3, quickResearchDuration))
		r.MaxTokens = min(r.MaxTokens, max(r.MaxTokens/3, quickResearchTokens))
	}
	return nil
}

// with returns s with o applied to a call of tool, or s itself when o
// changes nothing.
func (s *Snapshot) with(tool string, o Override) (*Snapshot, error) {
	if o.ExtractModel == "" && o.ResearchModel == "" && o.Research == (ResearchOverride{}) && o.Route == nil && o.Pin == "" {
		return s, nil
	}
	cfg := s.Config.Clone()
	for _, id := range []string{o.ExtractModel, o.ResearchModel} {
		if _, _, ok := cfg.ModelByID(id); id != "" && !ok {
			return nil, fmt.Errorf("model %q does not exist", id)
		}
	}
	if o.ExtractModel != "" {
		cfg.Fetch.Extract.Models = []string{o.ExtractModel}
	}
	if o.ResearchModel != "" {
		cfg.Research.Model = o.ResearchModel
	}
	if err := o.Research.apply(&cfg.Research); err != nil {
		return nil, err
	}
	if o.Route != nil {
		if err := cfg.TuneRoute(tool, o.Route.Provider, o.Route.Options, o.Route.ExtraBody); err != nil {
			return nil, err
		}
	}
	if o.Pin != "" {
		if err := cfg.PinRoute(tool, o.Pin); err != nil {
			return nil, err
		}
	}
	return &Snapshot{Version: s.Version, Config: cfg, Client: s.Client}, nil
}

// under returns s as a key with policy p sees it, or s itself when p changes
// nothing.
func (s *Snapshot) under(p store.KeyPolicy) *Snapshot {
	exists := func(id string) bool {
		_, _, ok := s.Config.ModelByID(id)
		return id != "" && ok
	}
	var models []string
	for _, id := range p.ExtractModels {
		if exists(id) {
			models = append(models, id)
		}
	}
	r := p.Research
	if len(models) == 0 && !exists(p.ResearchModel) && r.MaxSteps == 0 && r.MaxDurationSeconds == 0 && r.MaxTokens == 0 {
		return s
	}
	cfg := s.Config.Clone()
	if len(models) > 0 {
		cfg.Fetch.Extract.Models = models
	}
	if exists(p.ResearchModel) {
		cfg.Research.Model = p.ResearchModel
	}
	if r.MaxSteps > 0 {
		cfg.Research.MaxSteps = min(cfg.Research.MaxSteps, r.MaxSteps)
	}
	if r.MaxDurationSeconds > 0 {
		cfg.Research.MaxDurationSeconds = min(cfg.Research.MaxDurationSeconds, r.MaxDurationSeconds)
	}
	if r.MaxTokens > 0 {
		cfg.Research.MaxTokens = min(cfg.Research.MaxTokens, r.MaxTokens)
	}
	changes := map[string]any{}
	if !reflect.DeepEqual(s.Config.Fetch.Extract.Models, cfg.Fetch.Extract.Models) {
		changes["extract_models"] = cfg.Fetch.Extract.Models
	}
	before, after := s.Config.Research, cfg.Research
	if before.Model != after.Model {
		changes["research_model"] = after.Model
	}
	if before.MaxSteps != after.MaxSteps {
		changes["max_steps"] = after.MaxSteps
	}
	if before.MaxDurationSeconds != after.MaxDurationSeconds {
		changes["max_duration_seconds"] = after.MaxDurationSeconds
	}
	if before.MaxTokens != after.MaxTokens {
		changes["max_tokens"] = after.MaxTokens
	}
	return &Snapshot{Version: s.Version, Config: cfg, Client: s.Client, policy: changes}
}

// View returns the current configuration as caller's key sees it.
func (a *App) View(caller Caller) *Snapshot { return a.Snapshot().under(caller.Policy) }

// view returns the configuration a call of tool by caller runs on.
func (a *App) view(caller Caller, tool string, o Override) (*Snapshot, error) {
	quickPolicy := tool == config.ToolResearch && caller.Policy.Research.QuickOnly && !o.Research.Quick
	if quickPolicy {
		o.Research.Quick = true
	}
	s, err := a.Snapshot().with(tool, o)
	if err != nil {
		return nil, err
	}
	// The key's ceilings come last, so no effort lifts a run above them.
	s = s.under(caller.Policy)
	if quickPolicy {
		if s.policy == nil {
			s.policy = map[string]any{}
		}
		s.policy["quick_only"] = true
	}
	return s, nil
}

// admitResearch counts a research run of caller's key in, unless the key
// already has as many under way as it may. The run is over when the returned
// function is called.
func (a *App) admitResearch(caller Caller) (func(), error) {
	limit := caller.Policy.Research.Concurrency
	if limit <= 0 {
		return func() {}, nil
	}
	a.researchMu.Lock()
	defer a.researchMu.Unlock()
	if a.researching[caller.KeyID] >= limit {
		return nil, fmt.Errorf("this API key already has %d research runs under way, which is as many as it may; wait for one to finish or stop it with research_cancel", limit)
	}
	a.researching[caller.KeyID]++
	return func() {
		a.researchMu.Lock()
		defer a.researchMu.Unlock()
		if a.researching[caller.KeyID]--; a.researching[caller.KeyID] <= 0 {
			delete(a.researching, caller.KeyID)
		}
	}, nil
}

func (a *App) install(cfg *config.Config) {
	var version int64 = 1
	if prev := a.snapshot.Load(); prev != nil {
		version = prev.Version + 1
		prev.Client.CloseIdleConnections()
	}
	a.Limits.Breaker.Configure(core.BreakerSettings{
		Enabled:  cfg.Breaker.Enabled,
		Failures: cfg.Breaker.Failures,
		Window:   time.Duration(cfg.Breaker.WindowSeconds) * time.Second,
		Cooldown: time.Duration(cfg.Breaker.CooldownSeconds) * time.Second,
	})
	a.snapshot.Store(&Snapshot{Version: version, Config: cfg, Client: newClient(cfg.Network.Proxy)})
	if a.Workers != nil {
		a.Workers.Recheck()
	}
}

// SaveConfig validates, persists and activates cfg. Limiter windows carry
// over, and so does the page cache unless the fetch routes or the routing
// rules changed.
func (a *App) SaveConfig(ctx context.Context, cfg *config.Config) error {
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	// The document carries the provider keys, so it is encrypted at rest.
	if data, err = a.Store.Seal(configKey, data); err != nil {
		return err
	}
	a.saveMu.Lock()
	defer a.saveMu.Unlock()
	if err := a.Store.Set(ctx, configKey, data); err != nil {
		return err
	}
	prev := a.Snapshot().Config
	a.install(cfg)
	if reflect.DeepEqual(prev.Fetch.Routes, cfg.Fetch.Routes) && reflect.DeepEqual(prev.Routing, cfg.Routing) && reflect.DeepEqual(workerProfiles(prev), workerProfiles(cfg)) {
		a.fetcher.ClearAnswers()
	} else {
		// A provider's options change what it returns for the same URL, a
		// rule changes which provider reads it, and another browser profile
		// may be signed in where the last one was not.
		a.fetcher.ClearCache()
	}
	return nil
}

// workerProfiles lists, in the order they are tried, the workers switched on
// and the browser profile each reads with: which profile reads a page
// changes with any of it.
func workerProfiles(cfg *config.Config) []string {
	var out []string
	for _, f := range cfg.Fetchers {
		for _, w := range f.Workers {
			if w.Enabled {
				out = append(out, f.ID+"/"+w.ID+"/"+w.Profile)
			}
		}
	}
	return out
}

func newClient(proxy string) *http.Client {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	if proxy != "" {
		if u, err := url.Parse(proxy); err == nil {
			transport.Proxy = http.ProxyURL(u)
		}
	}
	// No client timeout: every call carries its own deadline.
	return &http.Client{Transport: transport}
}

func (a *App) fetchRuntime(s *Snapshot, o Override) fetch.Runtime {
	// A page read with parameters of its own must not answer later calls.
	return fetch.Runtime{Config: s.Config, Client: s.Client, LLMClient: s.Client, NoCache: o.NoCache || o.Route != nil, Workers: a.Workers}
}

// logCall writes the request log entry of a finished tool call.
func (a *App) logCall(ctx context.Context, s *Snapshot, caller Caller, tool string, trace *core.Trace, entry store.LogEntry, request, response any) {
	status := entry.Status
	if ctx.Err() != nil {
		status = "canceled"
		entry.Status = store.StatusError
		entry.Error = context.Cause(ctx).Error()
	}
	trace.Seal(status, entry.Error)
	entry.CallID = trace.CallID
	entry.Trace, _ = json.Marshal(trace.Nodes())
	entry.TS = trace.Start.UnixMilli()
	entry.Tool = tool
	entry.Source = caller.Source
	entry.APIKeyID, entry.APIKeyName = caller.KeyID, caller.KeyName
	entry.ClientIP, entry.UserAgent = caller.IP, truncate(caller.UserAgent, 512)
	entry.DurationMs = time.Since(trace.Start).Milliseconds()
	entry.Usage = trace.Usage()
	entry.Attempts, _ = json.Marshal(trace.Attempts())
	entry.Request = capture(request, 8<<10)
	if s.Config.Logs.CaptureBody {
		entry.Response = capture(response, 24<<10)
	}
	entry.Summary = truncate(entry.Summary, 500)
	entry.Error = truncate(entry.Error, 2000)
	a.Logs.Write(entry)
	a.Live.Finish(trace.CallID, core.CallDone{CallID: trace.CallID, Status: status, DurationMs: entry.DurationMs, Error: entry.Error})
	if caller.KeyID != 0 {
		a.usage.Record(usageOf(entry, trace)...)
	}
}

// FlushUsage writes the usage still held in memory, so that a report read
// next includes the calls that just ended.
func (a *App) FlushUsage() { a.usage.Flush() }

// usageOf is what the finished call of entry adds to the usage of its key:
// the call itself, every request that reached a provider or a model, and the
// tokens each model spent.
func usageOf(entry store.LogEntry, trace *core.Trace) []store.UsageSample {
	sample := func(kind, name string, count store.UsageCount) store.UsageSample {
		return store.UsageSample{TS: entry.TS, KeyID: entry.APIKeyID, Tool: entry.Tool, Kind: kind, Name: name, UsageCount: count}
	}
	call := store.UsageCount{Calls: 1}
	if entry.Status == store.StatusError {
		call.Errors = 1
	}
	samples := []store.UsageSample{sample(store.UsageCall, "", call)}
	for _, attempt := range trace.Attempts() {
		count := store.UsageCount{Calls: 1}
		switch attempt.Status {
		case core.AttemptError:
			count.Errors = 1
		case core.AttemptOK, core.AttemptCanceled:
			// A hedge that lost the race was sent all the same.
		default:
			// Answered from the cache, or never sent.
			continue
		}
		kind := attempt.Kind
		if kind == "llm" {
			kind = store.UsageModel
		}
		samples = append(samples, sample(kind, attempt.Provider, count))
	}
	for model, usage := range trace.ModelUsage() {
		samples = append(samples, sample(store.UsageModel, model, store.UsageCount{Usage: usage}))
	}
	return samples
}

func capture(v any, limit int) string {
	if v == nil {
		return ""
	}
	data, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return truncate(string(data), limit)
}

func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}

// traced returns the trace of ctx, adding a new one when there is none. A
// caller that wants to show the upstream calls passes its own.
func traced(ctx context.Context) (context.Context, *core.Trace) {
	if trace := core.TraceFrom(ctx); trace != nil {
		return ctx, trace
	}
	trace := core.NewTrace()
	return core.WithTrace(ctx, trace), trace
}

// Search serves the search tool. The error is an invalid-arguments error.
// The upstream calls land in the trace of ctx when it carries one.
func (a *App) Search(ctx context.Context, caller Caller, args search.Args, o Override) ([]search.QueryResult, error) {
	s, err := a.view(caller, config.ToolSearch, o)
	if err != nil {
		return nil, err
	}
	if err := args.Validate(s.Config); err != nil {
		return nil, err
	}
	ctx, trace, cancel := a.startCall(ctx, s, caller, config.ToolSearch, strings.Join(args.Queries, " | "), "", args, o)
	defer cancel()
	results := search.Run(ctx, s.Config, s.Client, a.Limits, args)
	if ctx.Err() != nil {
		for i := range results {
			results[i].Error = context.Cause(ctx).Error()
		}
	}

	entry := store.LogEntry{Status: store.StatusError, Summary: strings.Join(args.Queries, " | ")}
	var engines []string
	for _, r := range results {
		if r.Error == "" {
			entry.Status = store.StatusOK
			if !slices.Contains(engines, r.Engine) {
				engines = append(engines, r.Engine)
			}
		} else if entry.Error == "" {
			entry.Error = r.Error
		}
	}
	entry.Provider = strings.Join(engines, ",")
	a.logCall(ctx, s, caller, config.ToolSearch, trace, entry, args, results)
	return results, nil
}

// DevSearch serves the dev_search tool. The error is an invalid-arguments
// error. The upstream calls land in the trace of ctx when it carries one.
func (a *App) DevSearch(ctx context.Context, caller Caller, args search.DevArgs, o Override) (search.DevResult, error) {
	s, err := a.view(caller, config.ToolDevSearch, o)
	if err != nil {
		return search.DevResult{}, err
	}
	if err := args.Validate(s.Config); err != nil {
		return search.DevResult{}, err
	}
	ctx, trace, cancel := a.startCall(ctx, s, caller, config.ToolDevSearch, args.Query, "", args, o)
	defer cancel()
	result := search.RunDev(ctx, s.Config, s.Client, a.Limits, args)
	if ctx.Err() != nil {
		result.Error = context.Cause(ctx).Error()
	}

	entry := store.LogEntry{Status: store.StatusOK, Summary: args.Query, Provider: result.Engine, Error: result.Error}
	if result.Error != "" {
		entry.Status = store.StatusError
	}
	a.logCall(ctx, s, caller, config.ToolDevSearch, trace, entry, args, result)
	return result, nil
}

// XSearch serves the x_search tool. The error is an invalid-arguments
// error. The upstream calls land in the trace of ctx when it carries one.
func (a *App) XSearch(ctx context.Context, caller Caller, args social.XArgs, o Override) (social.XResult, error) {
	s, err := a.view(caller, config.ToolXSearch, o)
	if err != nil {
		return social.XResult{}, err
	}
	if err := args.Validate(s.Config); err != nil {
		return social.XResult{}, err
	}
	ctx, trace, cancel := a.startCall(ctx, s, caller, config.ToolXSearch, args.Query, "", args, o)
	defer cancel()
	result := social.RunX(ctx, s.Config, a.Limits, a.Workers, args)
	if ctx.Err() != nil {
		result.Error = context.Cause(ctx).Error()
	}

	entry := store.LogEntry{Status: store.StatusOK, Summary: args.Query, Provider: result.Fetcher, Error: result.Error}
	if result.Error != "" {
		entry.Status = store.StatusError
	}
	a.logCall(ctx, s, caller, config.ToolXSearch, trace, entry, args, result)
	return result, nil
}

// Fetch serves the fetch tool. The error is an invalid-arguments error.
// The upstream calls land in the trace of ctx when it carries one.
func (a *App) Fetch(ctx context.Context, caller Caller, args fetch.Args, o Override) (fetch.Result, error) {
	s, err := a.view(caller, config.ToolFetch, o)
	if err != nil {
		return fetch.Result{}, err
	}
	if err := args.Validate(s.Config); err != nil {
		return fetch.Result{}, err
	}
	ctx, trace, cancel := a.startCall(ctx, s, caller, config.ToolFetch, args.URL, "", args, o)
	defer cancel()
	result := a.fetcher.Run(ctx, a.fetchRuntime(s, o), args)
	if ctx.Err() != nil {
		result.Error = context.Cause(ctx).Error()
	}

	entry := store.LogEntry{Status: store.StatusOK, Summary: args.URL, Provider: result.Engine, Error: result.Error}
	if result.Error != "" {
		entry.Status = store.StatusError
	}
	a.logCall(ctx, s, caller, config.ToolFetch, trace, entry, args, result)
	return result, nil
}

// ClearFetchCache drops the cached pages and answers.
func (a *App) ClearFetchCache() { a.fetcher.ClearCache() }

// FetchCacheStats returns the number of cached pages and their size in bytes.
func (a *App) FetchCacheStats() (entries, bytes int) { return a.fetcher.CacheStats() }

// ResearchAvailable reports whether the research tool can run under s.
func ResearchAvailable(s *Snapshot) bool {
	return s.Config.Research.Enabled && s.Config.Research.Configured()
}

// Research runs the research agent to completion. progress may be nil.
func (a *App) Research(ctx context.Context, caller Caller, req research.Request, o Override, progress func(research.Event)) (research.Result, error) {
	return a.research(ctx, caller, req, o, "", progress)
}

// research runs as Research does; the log entry names the task of the run, if it has one.
func (a *App) research(ctx context.Context, caller Caller, req research.Request, o Override, task string, progress func(research.Event)) (research.Result, error) {
	s, err := a.view(caller, config.ToolResearch, o)
	if err != nil {
		return research.Result{}, err
	}
	if err := req.Validate(); err != nil {
		return research.Result{}, err
	}
	if !ResearchAvailable(s) {
		return research.Result{}, fmt.Errorf("research is not enabled")
	}

	ctx, trace, cancel := a.startCall(ctx, s, caller, config.ToolResearch, req.Question, task, req, o)
	defer cancel()
	var progressMu sync.Mutex
	report := func(event research.Event) {
		if progress != nil {
			progressMu.Lock()
			defer progressMu.Unlock()
			progress(event)
		}
	}

	var result research.Result
	model, err := llm.NewModel(ctx, s.Config, s.Config.Research.Model, s.Client)
	if err == nil {
		// The agent's own tool calls run against the same snapshot and land
		// in this call's trace instead of the request log.
		tools := research.Tools{
			Search: func(ctx context.Context, args search.Args) ([]search.QueryResult, error) {
				if err := args.Validate(s.Config); err != nil {
					return nil, err
				}
				return search.Run(ctx, s.Config, s.Client, a.Limits, args), nil
			},
			Fetch: func(ctx context.Context, args fetch.Args) (fetch.Result, error) {
				if err := args.Validate(s.Config); err != nil {
					return fetch.Result{}, err
				}
				return a.fetcher.Run(ctx, a.fetchRuntime(s, Override{}), args), nil
			},
		}
		if search.DevAvailable(s.Config) {
			tools.DevSearch = func(ctx context.Context, args search.DevArgs) (search.DevResult, error) {
				if err := args.Validate(s.Config); err != nil {
					return search.DevResult{}, err
				}
				return search.RunDev(ctx, s.Config, s.Client, a.Limits, args), nil
			}
		}
		// Every request the agent makes counts against the model's limits.
		result, err = research.Run(ctx, s.Config.Research, model.Limited(a.Limits), tools, req, report)
	}

	entry := store.LogEntry{Status: store.StatusOK, Summary: req.Question, Provider: s.Config.Research.Model, TaskID: task}
	if err != nil {
		entry.Status, entry.Error = store.StatusError, err.Error()
	}
	a.logCall(ctx, s, caller, config.ToolResearch, trace, entry, req, result)
	if ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	return result, err
}

// ResearchBudget is what a research task runs on, kept with the task.
type ResearchBudget struct {
	Model              string `json:"model"`
	Reading            string `json:"reading"`
	MaxSteps           int    `json:"max_steps"`
	MaxDurationSeconds int    `json:"max_duration_seconds"`
	MaxTokens          int64  `json:"max_tokens"`
	MaxContextTokens   int64  `json:"max_context_tokens"`
}

// PublicURL is the address people reach this server at: the configured one,
// or the one r came in on.
func (s *Snapshot) PublicURL(r *http.Request) string {
	if s.Config.Network.PublicURL != "" {
		return s.Config.Network.PublicURL
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// ReportURL is the page that shows the report of a research task to anyone
// who has the link. The task id is the secret: it cannot be guessed.
func (s *Snapshot) ReportURL(r *http.Request, id string) string {
	return s.PublicURL(r) + "/report/" + id
}

// ReportExpiry is when the task created at the given time, in ms, goes with
// its report: tasks are kept as long as the logs.
func (s *Snapshot) ReportExpiry(created int64) time.Time {
	return time.UnixMilli(created).AddDate(0, 0, s.Config.Logs.RetentionDays)
}

// StartResearch runs research in the background and returns the id of the
// task that holds its progress and its result.
func (a *App) StartResearch(ctx context.Context, caller Caller, req research.Request, o Override) (string, error) {
	release, err := a.admitResearch(caller)
	if err != nil {
		return "", err
	}
	id, err := a.createTask(ctx, caller, &req, o)
	if err != nil {
		release()
		return "", err
	}
	a.tasks.Go(func() {
		defer release()
		_, _ = a.runTask(a.background, id, caller, req, o, nil)
	})
	return id, nil
}

// ResearchTask runs research to completion as Research does and keeps it as
// a task, so that its report has a page. It returns the id of the task.
func (a *App) ResearchTask(ctx context.Context, caller Caller, req research.Request, o Override, progress func(research.Event)) (string, research.Result, error) {
	release, err := a.admitResearch(caller)
	if err != nil {
		return "", research.Result{}, err
	}
	defer release()
	id, err := a.createTask(ctx, caller, &req, o)
	if err != nil {
		return "", research.Result{}, err
	}
	result, err := a.runTask(ctx, id, caller, req, o, progress)
	return id, result, err
}

// createTask validates req and records a task for the run caller asks for.
func (a *App) createTask(ctx context.Context, caller Caller, req *research.Request, o Override) (string, error) {
	if err := req.Validate(); err != nil {
		return "", err
	}
	s, err := a.view(caller, config.ToolResearch, o)
	if err != nil {
		return "", err
	}
	if !ResearchAvailable(s) {
		return "", fmt.Errorf("research is not enabled")
	}
	r := s.Config.Research
	id := store.NewToken("rs_")
	if err := a.Store.CreateTask(ctx, id, req.Question, ResearchBudget{
		Model: r.Model, Reading: r.Reading, MaxSteps: r.MaxSteps, MaxDurationSeconds: r.MaxDurationSeconds,
		MaxTokens: r.MaxTokens, MaxContextTokens: r.MaxContextTokens,
	}); err != nil {
		return "", err
	}
	return id, nil
}

// runTask runs the research of task id until it ends or ctx does, and
// records its progress and its outcome with the task.
func (a *App) runTask(ctx context.Context, id string, caller Caller, req research.Request, o Override, progress func(research.Event)) (research.Result, error) {
	run, cancel := context.WithCancelCause(ctx)
	a.running.Store(id, cancel)
	defer a.running.Delete(id)
	defer cancel(nil)
	result, err := a.research(run, caller, req, o, id, func(event research.Event) {
		if event.Kind != "" {
			a.Store.AddTaskStep(a.background, id, store.TaskStep{Step: event.Step, Kind: event.Kind, Text: event.Text, Line: event.Line()})
		}
		a.Store.SetTaskSpent(a.background, id, event.Spent, event.Draft)
		if progress != nil {
			progress(event)
		}
	})
	// A run that failed before its first step has no totals to show. The
	// report and the draft are kept in columns of their own.
	var stats any
	if totals := result; totals.Ran() {
		totals.Report, totals.Draft = "", ""
		stats = totals
	}
	status, message := store.TaskDone, ""
	switch {
	case context.Cause(run) == errCanceled || errors.Is(err, ErrCallStopped):
		status, message = store.TaskCanceled, errCanceled.Error()
	case err != nil:
		status, message = store.TaskFailed, err.Error()
	}
	// ctx may be over by now: the caller of a run it waited for has gone.
	if ferr := a.Store.FinishTask(context.Background(), id, status, result.Report, message, stats); ferr != nil {
		slog.Error("store research result", "task", id, "error", ferr)
	}
	return result, err
}

var errCanceled = errors.New("the task was stopped")

// CancelResearch stops a research task under way. It reports whether the
// task was running.
func (a *App) CancelResearch(id string) bool {
	cancel, ok := a.running.Load(id)
	if ok {
		cancel.(context.CancelCauseFunc)(errCanceled)
	}
	return ok
}

// RunMaintenance prunes logs, sessions and the research tasks as old as the
// logs it drops, until ctx ends.
func (a *App) RunMaintenance(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		logs := a.Snapshot().Config.Logs
		a.Store.Prune(ctx, logs.RetentionDays, logs.MaxRows)
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}
