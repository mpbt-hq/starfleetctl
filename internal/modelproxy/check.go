// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult
//
// Model health check — verifies that every model served by the
// proxied provider is actually served and, optionally, that a minimal chat
// request succeeds. Transient upstream failures (rate limits, server faults,
// timeouts, and gRPC-style saturation) are retried; only hard errors mark a
// model as failed.
//
// The persisted health state lives in .starfleet-ai/var/model-health.json and
// is consumed by the web console (model dropdown badges) and by the
// `model-proxy check` diagnostics command.

package modelproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// CheckStatus is the health verdict for a single model.
type CheckStatus string

const (
	// StatusOK — served and (with probe) replies successfully.
	StatusOK CheckStatus = "ok"
	// StatusNotServed — listed in the catalog but not served by the provider
	// (filtered out upstream). opencode would silently fall back to another
	// model, so this is a (typically pre-existing) config issue, not a fault.
	StatusNotServed CheckStatus = "not-served"
	// StatusFailed — a hard upstream error (e.g. no-account/not-found, auth)
	// survived all retries.
	StatusFailed CheckStatus = "failed"
	// StatusDegraded — only transient errors (saturation, timeouts) persisted;
	// the model may work again shortly, but is currently unreliable.
	StatusDegraded CheckStatus = "degraded"
	// StatusUnknown — the served set could not be queried (provider down), so
	// no verdict beyond "listed" is possible.
	StatusUnknown CheckStatus = "unknown"
)

// ModelHealth is the per-model check result.
type ModelHealth struct {
	ID       string      `json:"id"`                // full catalog id ("<provider>/<model>")
	Provider string      `json:"provider"`          // proxied provider id
	Served   bool        `json:"served"`            // present in the provider's served set
	Status   CheckStatus `json:"status"`            // overall verdict
	Detail   string      `json:"detail,omitempty"`  // short human-readable reason
	Retries  int         `json:"retries,omitempty"` // probe retries performed
	// Reachable reports whether a chat probe roundtrip succeeded (only set
	// with probe=true).
	Reachable bool `json:"reachable,omitempty"`
	// ToolCalls reports whether the agent-capability probe observed a tool
	// call. nil = not probed; true/false = verdict.
	ToolCalls *bool `json:"tool_calls,omitempty"`
	// CapabilityNote carries the capability-probe detail when it failed
	// (e.g. "no tool_calls in reply").
	CapabilityNote string `json:"capability_note,omitempty"`
	// ProbeLatencyMS is the chat-probe roundtrip latency.
	ProbeLatencyMS int64 `json:"probe_latency_ms,omitempty"`
	// CheckedAt is when this verdict was produced.
	CheckedAt time.Time `json:"checked_at,omitempty"`
}

// CheckReport is the full result of one check run.
type CheckReport struct {
	At     time.Time     `json:"at"`
	Probe  bool          `json:"probe"` // whether chat probes were sent
	Models []ModelHealth `json:"models"`
	// Aggregates.
	Total     int `json:"total"`
	OK        int `json:"ok"`
	NotServed int `json:"not_served"`
	Failed    int `json:"failed"`
	Degraded  int `json:"degraded"`
	Unknown   int `json:"unknown"`
}

// HealthState is the persisted check state, keyed by full model id.
type HealthState struct {
	At     time.Time              `json:"at"`
	Probe  bool                   `json:"probe"`
	Models map[string]ModelHealth `json:"models"`
}

// HealthStatePath returns the persisted health-state file location.
func HealthStatePath(root string) string {
	return filepath.Join(root, ".starfleet-ai", "var", "model-health.json")
}

// LoadHealthState reads the persisted health state. A missing or corrupt file
// yields an empty state (not an error).
func LoadHealthState(root string) *HealthState {
	data, err := os.ReadFile(HealthStatePath(root))
	if err != nil {
		return &HealthState{Models: map[string]ModelHealth{}}
	}
	st := &HealthState{}
	if err := json.Unmarshal(data, st); err != nil {
		return &HealthState{Models: map[string]ModelHealth{}}
	}
	if st.Models == nil {
		st.Models = map[string]ModelHealth{}
	}
	return st
}

// WriteHealthState persists the health state atomically.
func WriteHealthState(root string, st *HealthState) error {
	path := HealthStatePath(root)
	if st.Models == nil {
		st.Models = map[string]ModelHealth{}
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("health state: marshal: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("health state: mkdir: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("health state: write: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("health state: rename: %w", err)
	}
	return nil
}

// Merge folds a fresh check report into the persisted state. Model ids not
// present in the newest run are dropped so removed models never linger.
func (st *HealthState) Merge(report *CheckReport) {
	merged := map[string]ModelHealth{}
	for _, mh := range report.Models {
		merged[mh.ID] = mh
	}
	st.Models = merged
	st.At = report.At
	st.Probe = report.Probe
}

// Get returns the persisted health for a model id and whether any is known.
func (st *HealthState) Get(id string) (ModelHealth, bool) {
	mh, ok := st.Models[id]
	return mh, ok
}

// RunCheck runs the health check over all models provided by the configured proxied and direct providers.
// With probe=true, one minimal chat request per served model validates that it actually accepts requests;
// transient failures are retried and only persist as "degraded", hard errors
// mark the model as "failed". Probe parallelism is controlled by
// cfg.Health.Parallel (default 4).
func RunCheck(root string, probe bool) (*CheckReport, error) {
	cfg, err := Load(root)
	if err != nil {
		return nil, err
	}
	return runCheckWithConfig(cfg, root, probe)
}

// runCheckWithConfig runs the check with an already-loaded config and the
// capability probe governed by cfg.Health.CapabilityProbe.
func runCheckWithConfig(cfg *Config, root string, probe bool) (*CheckReport, error) {
	// Reuse the already-loaded config and one provider catalog snapshot for the
	// advertised model list. Served-set verification below remains a fresh
	// backend query so stale local-proxy cache entries are still detected.
	catalog := cfg.LoadProviderCatalog()
	modelInfos := cfg.ModelInfosFromCatalog(catalog)
	report := &CheckReport{At: time.Now(), Probe: probe}
	if modelInfos == nil {
		appendUnknownCatalogModels(report, cfg, catalog, root, nil)
		report.Total = report.Unknown
		return report, nil
	}

	// Served set per provider, fetched once (not per model).
	type servedCache struct {
		ids  []string
		err  error
		done bool
	}
	registry := cfg.backendRegistryForUse()
	cache := make(map[string]*servedCache)
	servedFor := func(prov Provider) ([]string, error) {
		if c, ok := cache[prov.ID]; ok {
			return c.ids, c.err
		}
		ids, err := fetchModelsRetryWithRegistry(prov, registry)
		cache[prov.ID] = &servedCache{ids: ids, err: err, done: true}
		return ids, err
	}

	// Phase 1 (sequential): served listing + partition into probe candidates.
	var jobs []probeJob

	for _, info := range modelInfos {
		modelID := info.ID
		if modelID == "" {
			continue
		}
		provider := info.OwnedBy
		if provider == "" {
			continue
		}
		var prov Provider
		found := false
		for _, p := range cfg.Providers {
			if p.ID == provider {
				prov = p
				found = true
				break
			}
		}
		if !found {
			continue
		}
		if prov.isVirtual() {
			continue
		}
		served, servedErr := servedFor(prov)
		servedSet := modelSet(served)
		bareID := strings.TrimPrefix(modelID, provider+"/")
		if servedErr != nil {
			report.Models = append(report.Models, ModelHealth{
				ID: modelID, Provider: provider, Served: false,
				Status: StatusUnknown, Detail: "served listing unavailable: " + servedErr.Error(),
			})
			report.Unknown++
			continue
		}
		if !servedSet[bareID] {
			report.Models = append(report.Models, ModelHealth{
				ID: modelID, Provider: provider, Served: false,
				Status: StatusNotServed, Detail: "not in provider /v1/models listing (filtered or removed upstream)",
			})
			report.NotServed++
			continue
		}
		if !probe {
			report.Models = append(report.Models, ModelHealth{
				ID: modelID, Provider: provider, Served: true,
				Status: StatusOK, CheckedAt: report.At,
			})
			report.OK++
			continue
		}
		backend := registry.Get(prov.ID)
		if backend == nil {
			err := registry.InitError(prov.ID)
			if err == nil {
				err = fmt.Errorf("backend adapter unavailable")
			}
			report.Models = append(report.Models, ModelHealth{
				ID: modelID, Provider: provider, Served: true,
				Status: StatusUnknown, Detail: "probe backend unavailable: " + err.Error(),
			})
			report.Unknown++
			continue
		}
		jobs = append(jobs, probeJob{modelID: modelID, provider: provider, bareID: bareID, prov: prov, backend: backend})
	}

	// Phase 2 (parallel): chat probe + optional capability probe.
	if len(jobs) > 0 {
		parallel := cfg.Health.Parallel
		if parallel < 1 {
			parallel = 1
		}
		results := make([]ModelHealth, len(jobs))
		var wg sync.WaitGroup
		sem := make(chan struct{}, parallel)
		for i, job := range jobs {
			wg.Add(1)
			sem <- struct{}{}
			go func(idx int, job probeJob) {
				defer wg.Done()
				defer func() { <-sem }()
				results[idx] = runProbe(job, cfg, report.At)
			}(i, job)
		}
		wg.Wait()
		for _, mh := range results {
			report.Models = append(report.Models, mh)
			switch mh.Status {
			case StatusOK:
				report.OK++
			case StatusDegraded:
				report.Degraded++
			case StatusFailed:
				report.Failed++
			default:
				report.Unknown++
			}
		}
	}

	knownModels := make(map[string]bool, len(report.Models))
	for _, mh := range report.Models {
		knownModels[mh.ID] = true
	}
	appendUnknownCatalogModels(report, cfg, catalog, root, knownModels)
	report.Total = report.OK + report.NotServed + report.Failed + report.Degraded + report.Unknown
	return report, nil
}

// appendUnknownCatalogModels retains previously known models for providers
// whose catalog could not be loaded. A discovery failure is unknown
// availability, not evidence that the models were removed.
func appendUnknownCatalogModels(report *CheckReport, cfg *Config, catalog *ProviderCatalog, root string, known map[string]bool) {
	for id, previous := range LoadHealthState(root).Models {
		if known[id] || previous.Provider == "" {
			continue
		}
		if err := cfg.ProviderErrorFromCatalog(catalog, previous.Provider); err != nil {
			previous.Status = StatusUnknown
			previous.Detail = "provider catalog unavailable: " + err.Error()
			previous.CheckedAt = report.At
			previous.Retries = 0
			previous.Reachable = false
			previous.ToolCalls = nil
			previous.CapabilityNote = ""
			previous.ProbeLatencyMS = 0
			report.Models = append(report.Models, previous)
			report.Unknown++
		}
	}
}

// probeJob is one probe candidate.
type probeJob struct {
	modelID, provider, bareID string
	prov                      Provider
	backend                   Backend
}

// runProbe performs the chat probe (and, when enabled by config, the
// agent-capability probe) for one model and returns the full health verdict.
func runProbe(job probeJob, cfg *Config, at time.Time) ModelHealth {
	mh := ModelHealth{ID: job.modelID, Provider: job.provider, Served: true, Status: StatusOK, CheckedAt: at, Reachable: false}
	start := time.Now()
	detail, retries, ok := probeModel(job.backend, job.prov, job.bareID, probeTimeout(cfg))
	mh.Retries = retries
	mh.ProbeLatencyMS = time.Since(start).Milliseconds()
	if !ok {
		if strings.HasPrefix(detail, "transient:") {
			mh.Status = StatusDegraded
		} else {
			mh.Status = StatusFailed
		}
		mh.Detail = detail
		return mh
	}
	mh.Reachable = true
	if cfg.Health.CapabilityProbe {
		toolCalls, note := probeAgentCapability(job.backend, job.bareID, probeTimeout(cfg))
		mh.ToolCalls = &toolCalls
		if note != "" && note != "tool_calls ok" {
			mh.CapabilityNote = note
		}
	}
	return mh
}

// RunHealthBackground runs the automated health check loop: it runs once at
// startup and then every cfg.Health.Interval, persisting the fresh state via
// WriteHealthState after each run. It stops when ctx is done. Logs are written
// to the model-proxy log file (cfg.LogFile). This is spawned by Serve when the
// health interval is configured.
func RunHealthBackground(ctx context.Context, root string, cfg *Config) {
	logf, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer logf.Close()
	logf.WriteString(fmt.Sprintf("[health] background loop started (interval=%s, parallel=%d, capability=%v)\n",
		cfg.Health.Interval, cfg.Health.Parallel, cfg.Health.CapabilityProbe))

	run := func() {
		report, err := runCheckWithConfig(cfg, root, true)
		if err != nil {
			logf.WriteString(fmt.Sprintf("[health] run failed: %v\n", err))
			return
		}
		st := LoadHealthState(root)
		st.Merge(report)
		if err := WriteHealthState(root, st); err != nil {
			logf.WriteString(fmt.Sprintf("[health] persist failed: %v\n", err))
			return
		}
		// Tool-call capable subset (for strategy tuning).
		capable := 0
		for _, m := range report.Models {
			if m.Reachable && m.ToolCalls != nil && *m.ToolCalls {
				capable++
			}
		}
		logf.WriteString(fmt.Sprintf("[health] run %s: total=%d ok=%d (reachable, tool-capable=%d) failed=%d degraded=%d\n",
			report.At.Format(time.RFC3339), report.Total, report.OK, capable, report.Failed, report.Degraded))
	}

	run() // initial pass at startup
	t := time.NewTicker(cfg.Health.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			logf.WriteString("[health] loop stopped\n")
			return
		case <-t.C:
			run()
		}
	}
}

// fetchModelsRetryWithRegistry queries the provider catalog through a shared
// adapter and applies the provider's transient-retry policy, so a saturated
// upstream doesn't masquerade as "no models served".
func fetchModelsRetry(prov Provider) ([]string, error) {
	return fetchModelsRetryWithRegistry(prov, NewBackendRegistry([]Provider{prov}))
}

func fetchModelsRetryWithRegistry(prov Provider, registry *BackendRegistry) ([]string, error) {
	attempts := prov.MaxRetries + 1
	if attempts < 1 {
		attempts = 1
	}
	backend := registry.Get(prov.ID)
	if backend == nil {
		if err := registry.InitError(prov.ID); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("provider %s has no backend adapter", prov.ID)
	}
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		infos, err := fetchModelInfoWithBackend(ctx, prov, backend)
		cancel()
		if err == nil {
			ids := make([]string, 0, len(infos))
			for _, info := range infos {
				if info.ID != "" {
					ids = append(ids, info.ID)
				}
			}
			return ids, nil
		}
		lastErr = err
		if attempt < attempts && (retryableError(err) || transientStatus(statusOfError(err))) {
			time.Sleep(time.Duration(prov.RetryDelayMS) * time.Millisecond)
			continue
		}
	}
	return nil, lastErr
}

// statusOfError extracts a status code only from the legacy fetchModels
// error text. New adapters classify failures through ProviderError.Kind and
// Retryable; HTTP status is deliberately not exposed across the backend boundary.
func statusOfError(err error) int {
	if err == nil {
		return 0
	}
	var code int
	if _, scanErr := fmt.Sscanf(err.Error(), "models: upstream HTTP %d", &code); scanErr == nil {
		return code
	}
	return 0
}

// probeModel sends a minimal 1-token chat request to the provider and returns
// (detail, retries, ok). Transient failures (429/5xx, timeouts, saturation
// text) are retried; detail is prefixed "transient:" when only those
// persisted. Hard errors (e.g. 404 no-account, 401 auth) come back with a
// plain detail and ok=false.
func probeModel(backend Backend, prov Provider, model string, timeout time.Duration) (string, int, bool) {
	if backend == nil {
		return "backend unavailable", 0, false
	}
	attempts := prov.MaxRetries + 1
	if attempts < 1 {
		attempts = 1
	}
	retries := 0
	invocation := Invocation{
		Model: model,
		Messages: []BackendMessage{{
			Role: "user",
			Parts: []InputPart{{Kind: PartText, Text: "ping"}},
		}},
		Options:    GenerationOptions{MaxOutputTokens: 1},
		ReplaySafe: true,
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		_, err := backend.Invoke(ctx, invocation)
		cancel()
		if err == nil {
			return "", retries, true
		}
		message := firstLine(err.Error())
		if !retryableError(err) {
			return message, retries, false
		}
		if attempt == attempts {
			return "transient:" + message, retries, false
		}
		retries++
		delay := time.Duration(prov.RetryDelayMS) * time.Millisecond
		if delay > 0 {
			time.Sleep(delay)
		}
	}
	return "transient:request failed", retries, false
}

// probeTimeout returns the configured probe timeout (30s default).
func probeTimeout(cfg *Config) time.Duration {
	if cfg != nil && cfg.Health.Timeout > 0 {
		return cfg.Health.Timeout
	}
	return 30 * time.Second
}

// probeAgentCapability sends a transport-neutral invocation that forces a
// tool call and reports whether the model returned one.
func probeAgentCapability(backend Backend, model string, timeout time.Duration) (toolCalls bool, note string) {
	if backend == nil {
		return false, "backend unavailable"
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	response, err := backend.Invoke(ctx, Invocation{
		Model: model,
		Messages: []BackendMessage{{
			Role: "user",
			Parts: []InputPart{{Kind: PartText, Text: "call_e2e_check"}},
		}},
		Tools: []ToolDefinition{{
			Type: "function", Name: "e2e_check",
			Description: "end-to-end capability probe",
			Parameters: map[string]any{"type": "object", "properties": map[string]any{}},
		}},
		Options: GenerationOptions{
			MaxOutputTokens: 2000,
			ToolChoice:      &ToolChoice{Mode: "function", Name: "e2e_check"},
		},
		ReplaySafe: true,
	})
	if err != nil {
		return false, firstLine(err.Error())
	}
	for _, choice := range response.Choices {
		for _, part := range choice.Parts {
			if part.Kind == PartToolCall && part.ToolCall != nil {
				return true, "tool_calls ok"
			}
		}
	}
	for _, part := range response.Parts {
		if part.Kind == PartToolCall && part.ToolCall != nil {
			return true, "tool_calls ok"
		}
	}
	return false, "no tool_calls in reply"
}

// firstLine returns the first non-empty line of s, trimmed and bounded (for
// report bodies).
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	const max = 240
	if len(s) > max {
		s = s[:max] + "…"
	}
	return s
}

// modelSet converts a model id list into a set.
func modelSet(ids []string) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}
