// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/metux/starfleetctl/internal/config"
)

// rotatingWriter implements io.Writer with time-based rotation (daily at midnight).
// It writes to a log file and rotates when the day changes.
type rotatingWriter struct {
	mu         sync.Mutex
	file       *os.File
	path       string
	currentDay int // day of year
}

func newRotatingWriter(path string) (*rotatingWriter, error) {
	rw := &rotatingWriter{path: path}
	if err := rw.rotate(); err != nil {
		return nil, err
	}
	return rw, nil
}

func (rw *rotatingWriter) currentDayOfYear() int {
	return time.Now().YearDay()
}

func (rw *rotatingWriter) rotate() error {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	day := rw.currentDayOfYear()
	if rw.file != nil && day == rw.currentDay {
		return nil
	}
	if rw.file != nil {
		_ = rw.file.Close()
	}
	f, err := os.OpenFile(rw.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	rw.file = f
	rw.currentDay = day
	return nil
}

func (rw *rotatingWriter) Write(p []byte) (int, error) {
	if err := rw.rotate(); err != nil {
		return 0, err
	}
	rw.mu.Lock()
	defer rw.mu.Unlock()
	return rw.file.Write(p)
}

// close closes the underlying file.
func (rw *rotatingWriter) Close() error {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if rw.file != nil {
		err := rw.file.Close()
		rw.file = nil
		return err
	}
	return nil
}

// ModelInfo is one model entry served by GET /v1/models. The upstream fields
// (id, object, created, owned_by) are taken verbatim from the backend's
// /models response; Label/Context/Caps are enriched from the opencode model
// catalog (the upstreams themselves only expose the bare OpenAI fields).
type ModelInfo struct {
	ID            string   `json:"id"`
	Object        string   `json:"object,omitempty"`
	Created       int64    `json:"created,omitempty"`
	OwnedBy       string   `json:"owned_by,omitempty"`
	Label         string   `json:"label,omitempty"`
	Context       int      `json:"context,omitempty"`
	Output        int      `json:"output,omitempty"`
	Caps          []string `json:"caps,omitempty"`
	ContextWindow int      `json:"context_window,omitempty"` // effective context window for strategy
}

// StrategyState tracks the runtime state of a strategy.
type StrategyState struct {
	Name            string
	Type            config.ModelProxyStrategyType
	EffectiveLimit  int
	Models          []config.ModelProxyStrategyModel
	CurrentIndex    int                             // for round-robin
	StickyModel     string                          // for weighted sticky: chosen model
	StickyChosenAt  time.Time                       // when sticky model was chosen
	CircuitBreakers map[string]*CircuitBreakerState // per-model circuit breaker
	ModelMetrics    map[string]*ModelMetrics        // per-model metrics
	mu              sync.Mutex
}

// CircuitBreakerStateEnum represents the circuit breaker state.
type CircuitBreakerStateEnum int

const (
	CircuitBreakerClosed CircuitBreakerStateEnum = iota
	CircuitBreakerOpen
	CircuitBreakerHalfOpen
)

// circuitBreakerCooldown is how long an Open circuit breaker stays out of
// rotation before it is given a HalfOpen probe. It must be enforced from the
// routing path as well (see breakerStateForRoutingLocked): a model whose
// breaker is Open is skipped by every strategy, so checkCircuitBreaker would
// otherwise never run for it and the breaker could never recover.
const circuitBreakerCooldown = 5 * time.Minute

// CircuitBreakerState represents the circuit breaker for a model.
type CircuitBreakerState struct {
	State           CircuitBreakerStateEnum
	FailureCount    int
	SuccessCount    int
	LastFailure     time.Time
	LastStateChange time.Time
	mu              sync.Mutex
}

// ModelMetrics tracks metrics for a model.
type ModelMetrics struct {
	RequestCount        int64
	ErrorCount          int64
	TotalLatency        time.Duration
	TotalTokens         int64
	ConsecutiveFailures int
	LastRequest         time.Time
	mu                  sync.Mutex
}

// SessionAffinity maps session ID to chosen model for sticky routing.
type SessionAffinity struct {
	mu      sync.Mutex
	mapping map[string]string // sessionID -> modelID
}

// Proxy is the local OpenAI-compatible model API server that fronts the
// configured upstream providers.
type Proxy struct {
	root            string
	cfg             *Config
	logger          *log.Logger
	logWriter       *rotatingWriter
	// One cached provider catalog snapshot backs both model metadata and
	// model-ID routing, avoiding independent cache timestamps and stale sets.
	catalogMu       sync.RWMutex
	catalogs        map[string]providerModelCatalog
	tracker         *shipTracker
	mux             *http.ServeMux
	backends        *BackendRegistry

	// Saturation gate per provider: when a provider returns 429/saturation,
	// subsequent requests wait behind a single cooldown timer that respects
	// Retry-After headers, instead of each request retrying individually.
	satMu           sync.Mutex
	sat             map[string]*saturationState

	// Strategy routing
	strategyMu      sync.RWMutex
	strategies      map[string]*StrategyState
	sessionAffinity *SessionAffinity
}

type providerModelCatalog struct {
	infos []ModelInfo
	set   map[string]bool
	at    time.Time
	err   error
}

// saturationState tracks the saturation cooldown for a single provider.
type saturationState struct {
	providerID    string
	cooldownUntil time.Time
	retryAfter    time.Duration
}

// New builds a Proxy from a resolved config.
func New(cfg *Config) *Proxy {
	// Determine log file path: prefer environment variable (set by daemon), else config.
	logPath := os.Getenv("MODEL_PROXY_LOG_FILE")
	if logPath == "" {
		logPath = cfg.LogFile
	}
	// Create rotating writer for the log file.
	logWriter, err := newRotatingWriter(logPath)
	if err != nil {
		// Fallback to stderr if we can't open the log file.
		log.Printf("[model-proxy] warning: cannot open log file %s: %v; falling back to stderr", logPath, err)
	} else {
		// Replace the standard logger's output with our rotating writer.
		log.SetOutput(logWriter)
	}
	backends := cfg.backendRegistryForUse()
	p := &Proxy{
		cfg:             cfg,
		logger:          log.Default(),
		logWriter:       logWriter,
		catalogs:        map[string]providerModelCatalog{},
		tracker:         newShipTracker(),
		sat:             map[string]*saturationState{},
		strategies:      map[string]*StrategyState{},
		sessionAffinity: &SessionAffinity{mapping: make(map[string]string)},
		backends:        backends,
	}
	for _, prov := range cfg.Providers {
		if err := backends.InitError(prov.ID); err != nil {
			p.logf("provider %s: cannot initialize backend adapter: %v", prov.ID, err)
		}
	}
	p.mux = http.NewServeMux()
	p.mux.HandleFunc("/v1/models", p.handleModels)
	p.mux.HandleFunc("/v1/chat/completions", p.handleChat)
	p.mux.HandleFunc("/v1/ships", p.handleShips)
	p.mux.HandleFunc("/healthz", p.handleHealth)
	p.mux.HandleFunc("/v1/meta-models", p.handleMetaModels)
	p.mux.HandleFunc("/v1/meta-models/", p.handleMetaModelDispatch)
	p.mux.HandleFunc("/v1/meta-models/sessions", p.handleMetaModelSessions)
	p.mux.HandleFunc("/v1/meta-models/switch", p.handleMetaModelSwitch)
	p.mux.HandleFunc("/v1/meta-models/force", p.handleMetaModelForce)
	// Persisted model-health state (read-only query for agents / web).
	p.mux.HandleFunc("/v1/model-health", p.handleModelHealth)
	// Initialize strategy state
	p.initStrategies()
	return p
}

// Handler returns the HTTP handler (for testing).
func (p *Proxy) Handler() http.Handler { return p.mux }

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	// Wrap response writer to capture status code.
	rw := &responseRecorder{ResponseWriter: w}
	p.mux.ServeHTTP(rw, r)
	duration := time.Since(start)
	ship := shipFromRequest(r.Header.Get("Authorization"))
	p.logf("request: method=%s path=%s remote=%s ship=%s status=%d latency=%s", r.Method, r.URL.Path, r.RemoteAddr, ship, rw.status, duration)
}

type responseRecorder struct {
	http.ResponseWriter
	status int
}

func (rw *responseRecorder) WriteHeader(statusCode int) {
	rw.status = statusCode
	rw.ResponseWriter.WriteHeader(statusCode)
}

func (rw *responseRecorder) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}

func (rw *responseRecorder) Flush() {
	if flusher, ok := rw.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (rw *responseRecorder) FlushError() error {
	if flusher, ok := rw.ResponseWriter.(interface{ FlushError() error }); ok {
		return flusher.FlushError()
	}
	if flusher, ok := rw.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
		return nil
	}
	return http.ErrNotSupported
}

func (p *Proxy) logf(format string, args ...any) {
	p.logger.Printf("[model-proxy] "+format, args...)
}

func (p *Proxy) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{"ok": true})
}

// handleModelHealth serves the persisted model-health state (written by a
// check run or the automated background loop). Read-only query path for
// agents and the web console — performs no live upstream requests.
func (p *Proxy) handleModelHealth(w http.ResponseWriter, _ *http.Request) {
	if p.root == "" {
		writeJSON(w, map[string]any{"error": "proxy root not set"})
		return
	}
	writeJSON(w, LoadHealthState(p.root))
}

// initStrategies initializes the strategy state from config.
func (p *Proxy) initStrategies() {
	p.strategyMu.Lock()
	defer p.strategyMu.Unlock()
	for _, strat := range p.cfg.Strategies {
		ss := &StrategyState{
			Name:            strat.ID,
			Type:            config.ModelProxyStrategyType(strat.Strategy),
			EffectiveLimit:  strat.EffectiveLimit,
			Models:          strat.Models,
			CircuitBreakers: make(map[string]*CircuitBreakerState),
			ModelMetrics:    make(map[string]*ModelMetrics),
		}
		for _, m := range strat.Models {
			ss.CircuitBreakers[m.ID] = &CircuitBreakerState{
				State:           CircuitBreakerClosed,
				LastStateChange: time.Now(),
			}
			ss.ModelMetrics[m.ID] = &ModelMetrics{}
		}
		p.strategies[strat.ID] = ss
		p.logf("initialized strategy %s (type=%s, effective_limit=%d, models=%d)", strat.ID, strat.Strategy, strat.EffectiveLimit, len(strat.Models))
	}
}

// getStrategy returns the StrategyState for a given strategy ID.
func (p *Proxy) getStrategy(id string) *StrategyState {
	p.strategyMu.RLock()
	defer p.strategyMu.RUnlock()
	return p.strategies[id]
}

// getStrategyForModel finds the strategy that serves a given model. Per the
// meta-model architecture, a strategy is addressed by its own ID as a virtual
// model endpoint (e.g. "heavy-model" or "meta-model/heavy-model") — the real
// upstream models inside a strategy are never matched here, so requesting a
// real model (e.g. "big-pickle") always routes directly to its upstream and
// is never hijacked into a strategy.
func (p *Proxy) getStrategyForModel(model string) *StrategyState {
	// Accept an optional "<virtual-provider>/<strategy-id>" form so clients can
	// address strategies through the meta-model provider explicitly.
	if idx := strings.IndexByte(model, '/'); idx > 0 {
		for _, prov := range p.cfg.Providers {
			if prov.isVirtual() && prov.ID == model[:idx] {
				model = model[idx+1:]
				break
			}
		}
	}
	p.strategyMu.RLock()
	defer p.strategyMu.RUnlock()
	return p.strategies[model]
}

// routeStrategyModel picks the model to use for a request within a strategy.
// breakerStateForRoutingLocked returns the circuit-breaker state to use for a
// routing decision. An Open breaker whose cooldown has expired is advanced to
// HalfOpen here — making it selectable as a probe — and its measurement window
// is reset, so a model that has recovered can actually be tried again and
// closed. Without this, routeStrategyModel skips Open models forever and
// checkCircuitBreaker never runs for them, wedging the breaker until restart.
//
// The caller must hold ss.mu; this only locks the breaker and metrics.
func (p *Proxy) breakerStateForRoutingLocked(ss *StrategyState, modelID string) CircuitBreakerStateEnum {
	cb := ss.CircuitBreakers[modelID]
	if cb == nil {
		return CircuitBreakerClosed
	}
	cb.mu.Lock()
	state := cb.State
	if state == CircuitBreakerOpen && time.Since(cb.LastStateChange) > circuitBreakerCooldown {
		cb.State = CircuitBreakerHalfOpen
		cb.LastStateChange = time.Now()
		state = CircuitBreakerHalfOpen
		if metrics := ss.ModelMetrics[modelID]; metrics != nil {
			metrics.mu.Lock()
			metrics.RequestCount = 0
			metrics.ErrorCount = 0
			metrics.TotalLatency = 0
			metrics.TotalTokens = 0
			metrics.ConsecutiveFailures = 0
			metrics.mu.Unlock()
		}
		p.logf("circuit breaker HALF-OPEN for model %s in strategy %s (cooldown expired — probing)", modelID, ss.Name)
	}
	cb.mu.Unlock()
	return state
}

func (p *Proxy) routeStrategyModel(ss *StrategyState, sessionID, requestedModel string) (string, *Provider, error) {
	ss.mu.Lock()
	defer ss.mu.Unlock()

	if len(ss.Models) == 0 {
		return "", nil, fmt.Errorf("strategy %s has no models", ss.Name)
	}

	// Check if we have a sticky model for this session
	if ss.Type == config.ModelProxyStrategyTypeWeighted && ss.StickyModel != "" && sessionID != "" {
		if p.sessionAffinity != nil {
			p.sessionAffinity.mu.Lock()
			chosen, ok := p.sessionAffinity.mapping[sessionID]
			p.sessionAffinity.mu.Unlock()
			if ok && chosen != "" {
				// Keep the sticky model unless its breaker is Open (HalfOpen is
				// allowed, so a recovered model can be reused directly).
				if p.breakerStateForRoutingLocked(ss, chosen) != CircuitBreakerOpen {
					prov := ss.GetProviderForModel(chosen, p.cfg.Providers)
					if prov != nil {
						return chosen, prov, nil
					}
				}
			}
		}
	}

	var chosenModel string
	var chosenProv *Provider

	switch ss.Type {
	case config.ModelProxyStrategyTypeSingle:
		chosenModel = ss.Models[0].ID
		chosenProv = ss.GetProviderForModel(chosenModel, p.cfg.Providers)
	case config.ModelProxyStrategyTypeFallback:
		// Sort by priority (lower = first)
		for _, m := range ss.Models {
			if p.breakerStateForRoutingLocked(ss, m.ID) == CircuitBreakerOpen {
				continue // skip open circuit breakers (HalfOpen probes are allowed)
			}
			chosenModel = m.ID
			chosenProv = ss.GetProviderForModel(chosenModel, p.cfg.Providers)
			if chosenProv != nil {
				break
			}
		}
	case config.ModelProxyStrategyTypeRoundRobin:
		// Find next available model
		for i := 0; i < len(ss.Models); i++ {
			idx := (ss.CurrentIndex + i) % len(ss.Models)
			m := ss.Models[idx]
			if p.breakerStateForRoutingLocked(ss, m.ID) == CircuitBreakerOpen {
				continue
			}
			chosenModel = m.ID
			chosenProv = ss.GetProviderForModel(chosenModel, p.cfg.Providers)
			if chosenProv != nil {
				ss.CurrentIndex = (idx + 1) % len(ss.Models)
				break
			}
		}
	case config.ModelProxyStrategyTypeWeighted:
		// Sticky selection: choose a model weighted by weight, then stick to it
		if ss.StickyModel != "" && sessionID != "" {
			if p.sessionAffinity != nil {
				p.sessionAffinity.mu.Lock()
				chosen, ok := p.sessionAffinity.mapping[sessionID]
				p.sessionAffinity.mu.Unlock()
				if ok && chosen != "" {
					if p.breakerStateForRoutingLocked(ss, chosen) != CircuitBreakerOpen {
						chosenModel = chosen
						chosenProv = ss.GetProviderForModel(chosenModel, p.cfg.Providers)
					}
				}
			}
		}

		// If no sticky model or circuit breaker open, pick a new one
		if chosenModel == "" || chosenProv == nil {
			// Build weighted list of available models
			type weightedModel struct {
				model  string
				weight int
			}
			var available []weightedModel
			totalWeight := 0
			for _, m := range ss.Models {
				if p.breakerStateForRoutingLocked(ss, m.ID) == CircuitBreakerOpen {
					continue
				}
				prov := ss.GetProviderForModel(m.ID, p.cfg.Providers)
				if prov != nil {
					w := m.Weight
					if w <= 0 {
						w = 1
					}
					available = append(available, weightedModel{m.ID, w})
					totalWeight += w
				}
			}
			if len(available) == 0 {
				return "", nil, fmt.Errorf("no available models in strategy %s (all circuit breakers open)", ss.Name)
			}
			// Weighted random selection
			r := rand.Intn(totalWeight)
			accum := 0
			for _, am := range available {
				accum += am.weight
				if r < accum {
					chosenModel = am.model
					chosenProv = ss.GetProviderForModel(chosenModel, p.cfg.Providers)
					break
				}
			}
			// Set sticky model
			ss.StickyModel = chosenModel
			ss.StickyChosenAt = time.Now()
			if sessionID != "" && p.sessionAffinity != nil {
				p.sessionAffinity.mu.Lock()
				p.sessionAffinity.mapping[sessionID] = chosenModel
				p.sessionAffinity.mu.Unlock()
			}
		}
	}

	if chosenModel == "" || chosenProv == nil {
		return "", nil, fmt.Errorf("no available models in strategy %s", ss.Name)
	}

	return chosenModel, chosenProv, nil
}

// GetProviderForModel returns the Provider for a model in this strategy.
func (ss *StrategyState) GetProviderForModel(modelID string, providers []Provider) *Provider {
	for _, m := range ss.Models {
		if m.ID == modelID {
			for i := range providers {
				if providers[i].ID == m.Provider {
					return &providers[i]
				}
			}
		}
	}
	return nil
}

// recordStrategyMetrics records metrics for a model in a strategy.
func (p *Proxy) recordStrategyMetrics(ss *StrategyState, modelID string, latency time.Duration, tokens int, err error) {
	ss.mu.Lock()
	metrics := ss.ModelMetrics[modelID]
	ss.mu.Unlock()

	if metrics == nil {
		return
	}

	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	metrics.RequestCount++
	metrics.TotalLatency += latency
	metrics.TotalTokens += int64(tokens)
	metrics.LastRequest = time.Now()
	if err != nil {
		metrics.ErrorCount++
		metrics.ConsecutiveFailures++
	} else {
		metrics.ConsecutiveFailures = 0
	}
}

// checkCircuitBreaker checks and updates circuit breaker state based on heuristics.
func (p *Proxy) checkCircuitBreaker(ss *StrategyState, modelID string) {
	ss.mu.Lock()
	cb := ss.CircuitBreakers[modelID]
	metrics := ss.ModelMetrics[modelID]
	ss.mu.Unlock()

	if cb == nil || metrics == nil {
		return
	}

	cb.mu.Lock()
	defer cb.mu.Unlock()
	metrics.mu.Lock()
	defer metrics.mu.Unlock()

	// Probation: a HalfOpen breaker is judged only on the requests made since
	// it was re-probed (its window is reset on the Open→HalfOpen transition).
	// This must run before the lifetime heuristics below, otherwise a model
	// that had accumulated a high error rate could never close again.
	if cb.State == CircuitBreakerHalfOpen {
		if metrics.ConsecutiveFailures == 0 && metrics.RequestCount > 0 {
			p.logf("circuit breaker CLOSED for model %s in strategy %s (recovery)", modelID, ss.Name)
			cb.State = CircuitBreakerClosed
			cb.LastStateChange = time.Now()
		} else if metrics.ConsecutiveFailures >= 3 {
			p.logf("circuit breaker OPEN for model %s in strategy %s (half-open probe failed)", modelID, ss.Name)
			cb.State = CircuitBreakerOpen
			cb.LastStateChange = time.Now()
		}
		return
	}

	// Check consecutive failures threshold
	if metrics.ConsecutiveFailures >= 3 {
		if cb.State == CircuitBreakerClosed {
			p.logf("circuit breaker OPEN for model %s in strategy %s (consecutive failures: %d)", modelID, ss.Name, metrics.ConsecutiveFailures)
			cb.State = CircuitBreakerOpen
			cb.LastStateChange = time.Now()
		}
		return
	}

	// Check error rate threshold (20% in 5 minutes)
	if metrics.RequestCount > 10 {
		errorRate := float64(metrics.ErrorCount) / float64(metrics.RequestCount)
		if errorRate > 0.20 {
			if cb.State == CircuitBreakerClosed {
				p.logf("circuit breaker OPEN for model %s in strategy %s (error rate: %.2f%%)", modelID, ss.Name, errorRate*100)
				cb.State = CircuitBreakerOpen
				cb.LastStateChange = time.Now()
			}
			return
		}
	}

	// Check latency threshold (p95 > 30s)
	if metrics.RequestCount > 5 {
		avgLatency := metrics.TotalLatency / time.Duration(metrics.RequestCount)
		if avgLatency > 30*time.Second {
			if cb.State == CircuitBreakerClosed {
				p.logf("circuit breaker OPEN for model %s in strategy %s (avg latency: %v)", modelID, ss.Name, avgLatency)
				cb.State = CircuitBreakerOpen
				cb.LastStateChange = time.Now()
			}
			return
		}
	}

	// Check token throughput threshold (< 10 tokens/s)
	if metrics.RequestCount > 5 && metrics.TotalTokens > 0 {
		throughput := float64(metrics.TotalTokens) / metrics.TotalLatency.Seconds()
		if throughput < 10 {
			if cb.State == CircuitBreakerClosed {
				p.logf("circuit breaker OPEN for model %s in strategy %s (throughput: %.2f tokens/s)", modelID, ss.Name, throughput)
				cb.State = CircuitBreakerOpen
				cb.LastStateChange = time.Now()
			}
			return
		}
	}

	// Auto-recover: if open for more than the cooldown, go HalfOpen and reset
	// the measurement window so the probe is judged on fresh data. Routing also
	// performs this transition (breakerStateForRoutingLocked); this branch only
	// matters for a model that is not currently being selected.
	if cb.State == CircuitBreakerOpen && time.Since(cb.LastStateChange) > circuitBreakerCooldown {
		p.logf("circuit breaker HALF-OPEN for model %s in strategy %s (cooldown expired)", modelID, ss.Name)
		cb.State = CircuitBreakerHalfOpen
		cb.LastStateChange = time.Now()
		metrics.RequestCount = 0
		metrics.ErrorCount = 0
		metrics.TotalLatency = 0
		metrics.TotalTokens = 0
		metrics.ConsecutiveFailures = 0
	}
}
func (p *Proxy) providerModelSet(prov Provider) map[string]bool {
	p.providerModelInfo(prov)
	p.catalogMu.RLock()
	cached := p.catalogs[prov.ID]
	p.catalogMu.RUnlock()
	if cached.set == nil {
		return map[string]bool{}
	}
	return cached.set
}

// providerModelInfo returns the metadata and ID set from one cached provider
// catalog snapshot. Both routing and /models therefore observe the same
// upstream generation and refresh timestamp.
func (p *Proxy) providerModelInfo(prov Provider) []ModelInfo {
	p.catalogMu.RLock()
	cached, ok := p.catalogs[prov.ID]
	p.catalogMu.RUnlock()
	if ok && time.Since(cached.at) < 60*time.Second {
		return cloneModelInfos(cached.infos)
	}

	backend := p.backends.Get(prov.ID)
	var infos []ModelInfo
	var err error
	if backend == nil {
		err = p.backends.InitError(prov.ID)
		if err == nil {
			err = fmt.Errorf("provider %s has no backend adapter", prov.ID)
		}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		infos, err = fetchModelInfoWithBackend(ctx, prov, backend)
		cancel()
	}
	if err != nil {
		p.logf("model query %s: %v", prov.ID, err)
		infos = nil
	} else {
		for i := range infos {
			meta := catalog.lookup(infos[i].ID)
			if infos[i].Label == "" {
				infos[i].Label = meta.Label
			}
			if infos[i].Context == 0 {
				infos[i].Context = meta.Context
			}
			if infos[i].Output == 0 {
				infos[i].Output = meta.Output
			}
			if len(infos[i].Caps) == 0 {
				infos[i].Caps = append([]string(nil), meta.Caps...)
			}
		}
	}
	set := make(map[string]bool, len(infos))
	for _, info := range infos {
		if info.ID != "" {
			set[info.ID] = true
		}
	}
	p.catalogMu.Lock()
	p.catalogs[prov.ID] = providerModelCatalog{infos: cloneModelInfos(infos), set: set, at: time.Now(), err: err}
	p.catalogMu.Unlock()
	return cloneModelInfos(infos)
}

// providerModelError returns the discovery error associated with the
// current cached provider catalog, if any. Call providerModelInfo first so
// the cache entry is populated or refreshed.
func (p *Proxy) providerModelError(providerID string) error {
	p.catalogMu.RLock()
	defer p.catalogMu.RUnlock()
	return p.catalogs[providerID].err
}

// fetchModels queries an upstream OpenAI-compatible /models endpoint and
// returns the model ids.
func fetchModels(prov Provider) ([]string, error) {
	infos, err := fetchModelInfo(prov)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(infos))
	for _, m := range infos {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}

// fetchModelInfo queries a provider backend and converts its normalized
// catalog into the legacy ModelInfo shape consumed by the proxy and config
// generator. The provider filter remains outside the backend: it is proxy
// policy, not part of the provider protocol.
func fetchModelInfo(prov Provider) ([]ModelInfo, error) {
	registry := NewBackendRegistry([]Provider{prov})
	if err := registry.InitError(prov.ID); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return fetchModelInfoWithBackend(ctx, prov, registry.Get(prov.ID))
}

func fetchModelInfoWithBackend(ctx context.Context, prov Provider, backend Backend) ([]ModelInfo, error) {
	if backend == nil {
		return nil, fmt.Errorf("provider %s has no backend adapter", prov.ID)
	}
	catalog, err := backend.Models(ctx)
	if err != nil {
		return nil, err
	}
	infos := make([]ModelInfo, 0, len(catalog.Models))
	for _, model := range catalog.Models {
		info := ModelInfo{
			ID: model.ID, Object: model.Metadata["object"], OwnedBy: model.Metadata["owned_by"],
			Label: model.DisplayName, Context: model.ContextLimit, ContextWindow: model.ContextLimit,
			Output: model.OutputLimit, Caps: append([]string(nil), model.Capabilities...),
		}
		if created := model.Metadata["created"]; created != "" {
			info.Created, _ = strconv.ParseInt(created, 10, 64)
		}
		infos = append(infos, info)
	}
	return applyModelFilter(prov, infos), nil
}

func cloneModelInfos(infos []ModelInfo) []ModelInfo {
	cloned := append([]ModelInfo(nil), infos...)
	for i := range cloned {
		cloned[i].Caps = append([]string(nil), cloned[i].Caps...)
	}
	return cloned
}

// handleModels serves GET /v1/models — the consolidated list of all upstream
// models, enriched with display metadata (label, context, caps) from the
// opencode catalog. The listing is queried straight from the upstream /models
// endpoints (never from a static catalog file). With ?provider=<id> only that
// provider's models are returned (used by opencode-config generation to
// enumerate one backend's catalog).
//
// A virtual meta-model provider contributes one model endpoint per strategy,
// named by the strategy ID (never the real upstream models inside a strategy —
// those stay listed under their own real provider).
func (p *Proxy) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	providerID := r.URL.Query().Get("provider")
	data := []ModelInfo{}
	providerErrors := make(map[string]string)

	// Add provider models
	for _, prov := range p.cfg.Providers {
		if providerID != "" && prov.ID != providerID {
			continue
		}
		if prov.isVirtual() {
			// Virtual meta-model provider: synthesize one model endpoint per
			// strategy, named by the strategy ID.
			for _, strat := range p.cfg.Strategies {
				data = append(data, ModelInfo{
					ID:            strat.ID,
					Object:        "model",
					OwnedBy:       prov.ID,
					Label:         strat.ID,
					ContextWindow: strat.EffectiveLimit,
				})
			}
			continue
		}
		infos := p.providerModelInfo(prov)
		if err := p.providerModelError(prov.ID); err != nil {
			providerErrors[prov.ID] = err.Error()
		}
		// Apply the provider's model filter to the models this proxy serves.
		filtered := applyModelFilter(prov, infos)
		for _, m := range filtered {
			m.OwnedBy = prov.ID
			data = append(data, m)
		}
	}

	response := map[string]any{"object": "list", "data": data}
	if providerID != "" {
		if err := providerErrors[providerID]; err != "" {
			response["error"] = err
		}
	} else if len(providerErrors) > 0 {
		response["errors"] = providerErrors
	}
	writeJSON(w, response)
}

// handleMetaModels handles GET /v1/meta-models — list all strategies.
func (p *Proxy) handleMetaModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	type StrategyResponse struct {
		ID             string                              `json:"id"`
		Description    string                              `json:"description"`
		DefaultModel   string                              `json:"default_model"`
		Models         []config.ModelProxyStrategyModel    `json:"models"`
		Type           string                              `json:"strategy"`
		EffectiveLimit int                                 `json:"effective_limit"`
		Triggers       config.ModelProxyStrategyTriggers   `json:"triggers"`
		Heuristics     config.ModelProxyStrategyHeuristics `json:"heuristics"`
	}
	var resp []StrategyResponse
	for _, s := range p.cfg.Strategies {
		resp = append(resp, StrategyResponse{
			ID:             s.ID,
			Description:    s.Description,
			DefaultModel:   s.DefaultModel,
			Models:         s.Models,
			Type:           s.Strategy,
			EffectiveLimit: s.EffectiveLimit,
			Triggers:       s.Triggers,
			Heuristics:     s.Heuristics,
		})
	}
	writeJSON(w, resp)
}

// handleMetaModelDispatch handles GET /v1/meta-models/<strategy> — get strategy details.
func (p *Proxy) handleMetaModelDispatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	strategyID := strings.TrimPrefix(r.URL.Path, "/v1/meta-models/")
	if strategyID == "" {
		writeErr(w, 400, "strategy ID required")
		return
	}
	strat := p.getStrategy(strategyID)
	if strat == nil {
		writeErr(w, 404, "strategy not found")
		return
	}
	type StrategyDetailResponse struct {
		ID             string                              `json:"id"`
		Description    string                              `json:"description"`
		DefaultModel   string                              `json:"default_model"`
		Models         []config.ModelProxyStrategyModel    `json:"models"`
		Type           string                              `json:"strategy"`
		EffectiveLimit int                                 `json:"effective_limit"`
		Triggers       config.ModelProxyStrategyTriggers   `json:"triggers"`
		Heuristics     config.ModelProxyStrategyHeuristics `json:"heuristics"`
		// Runtime state
		CurrentIndex    int                    `json:"current_index"`
		StickyModel     string                 `json:"sticky_model"`
		CircuitBreakers map[string]string      `json:"circuit_breakers"`
		Metrics         map[string]interface{} `json:"metrics"`
	}
	cbStates := make(map[string]string)
	for modelID, cb := range strat.CircuitBreakers {
		cb.mu.Lock()
		cbStates[modelID] = fmt.Sprintf("%d", cb.State)
		cb.mu.Unlock()
	}
	metrics := make(map[string]interface{})
	for modelID, m := range strat.ModelMetrics {
		m.mu.Lock()
		metrics[modelID] = map[string]interface{}{
			"request_count":        m.RequestCount,
			"error_count":          m.ErrorCount,
			"avg_latency_ms":       float64(m.TotalLatency.Milliseconds()) / float64(max(1, m.RequestCount)),
			"total_tokens":         m.TotalTokens,
			"consecutive_failures": m.ConsecutiveFailures,
			"last_request":         m.LastRequest.Format(time.RFC3339),
		}
		m.mu.Unlock()
	}
	// Find the config for this strategy
	var stratConfig *config.ModelProxyStrategy
	for _, s := range p.cfg.Strategies {
		if s.ID == strategyID {
			stratConfig = &s
			break
		}
	}
	if stratConfig == nil {
		writeErr(w, 404, "strategy not found in config")
		return
	}

	resp := StrategyDetailResponse{
		ID:              strat.Name,
		Description:     stratConfig.Description,
		DefaultModel:    stratConfig.DefaultModel,
		Models:          strat.Models,
		Type:            stratConfig.Strategy,
		EffectiveLimit:  strat.EffectiveLimit,
		Triggers:        stratConfig.Triggers,
		Heuristics:      stratConfig.Heuristics,
		CurrentIndex:    strat.CurrentIndex,
		StickyModel:     strat.StickyModel,
		CircuitBreakers: cbStates,
		Metrics:         metrics,
	}
	writeJSON(w, resp)
}

// handleMetaModelSessions handles GET /v1/meta-models/sessions — list all sessions.
func (p *Proxy) handleMetaModelSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	if p.sessionAffinity == nil {
		writeJSON(w, map[string]any{"sessions": []string{}})
		return
	}
	p.sessionAffinity.mu.Lock()
	sessions := make(map[string]string)
	for k, v := range p.sessionAffinity.mapping {
		sessions[k] = v
	}
	p.sessionAffinity.mu.Unlock()
	writeJSON(w, map[string]any{"sessions": sessions})
}

// handleMetaModelSwitch handles POST /v1/meta-models/switch — manually switch a session's model.
func (p *Proxy) handleMetaModelSwitch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	var req struct {
		SessionID string `json:"session_id"`
		Strategy  string `json:"strategy"`
		Model     string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	if req.SessionID == "" || req.Strategy == "" || req.Model == "" {
		writeErr(w, 400, "session_id, strategy, and model are required")
		return
	}
	strat := p.getStrategy(req.Strategy)
	if strat == nil {
		writeErr(w, 404, "strategy not found")
		return
	}
	// Verify model is in strategy
	found := false
	for _, m := range strat.Models {
		if m.ID == req.Model {
			found = true
			break
		}
	}
	if !found {
		writeErr(w, 400, "model not in strategy")
		return
	}
	// Check circuit breaker
	strat.mu.Lock()
	cb := strat.CircuitBreakers[req.Model]
	strat.mu.Unlock()
	if cb != nil {
		cb.mu.Lock()
		if cb.State == CircuitBreakerOpen {
			cb.mu.Unlock()
			writeErr(w, 409, "model circuit breaker is open")
			return
		}
		cb.mu.Unlock()
	}
	// Set affinity
	if p.sessionAffinity != nil {
		p.sessionAffinity.mu.Lock()
		p.sessionAffinity.mapping[req.SessionID] = req.Model
		p.sessionAffinity.mu.Unlock()
	}
	// Update strategy sticky model
	strat.mu.Lock()
	strat.StickyModel = req.Model
	strat.StickyChosenAt = time.Now()
	strat.mu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "session_id": req.SessionID, "model": req.Model})
}

// handleMetaModelForce handles POST /v1/meta-models/force — force all sessions to use a model.
func (p *Proxy) handleMetaModelForce(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	var req struct {
		Strategy string `json:"strategy"`
		Model    string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	if req.Strategy == "" || req.Model == "" {
		writeErr(w, 400, "strategy and model are required")
		return
	}
	strat := p.getStrategy(req.Strategy)
	if strat == nil {
		writeErr(w, 404, "strategy not found")
		return
	}
	// Verify model is in strategy
	found := false
	for _, m := range strat.Models {
		if m.ID == req.Model {
			found = true
			break
		}
	}
	if !found {
		writeErr(w, 400, "model not in strategy")
		return
	}
	// Check circuit breaker
	strat.mu.Lock()
	cb := strat.CircuitBreakers[req.Model]
	strat.mu.Unlock()
	if cb != nil {
		cb.mu.Lock()
		if cb.State == CircuitBreakerOpen {
			cb.mu.Unlock()
			writeErr(w, 409, "model circuit breaker is open")
			return
		}
		cb.mu.Unlock()
	}
	// Update all session affinities
	if p.sessionAffinity != nil {
		p.sessionAffinity.mu.Lock()
		for sessionID := range p.sessionAffinity.mapping {
			p.sessionAffinity.mapping[sessionID] = req.Model
		}
		p.sessionAffinity.mu.Unlock()
	}
	// Update strategy sticky model
	strat.mu.Lock()
	strat.StickyModel = req.Model
	strat.StickyChosenAt = time.Now()
	strat.mu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "strategy": req.Strategy, "model": req.Model})
}

// transientStatus reports whether an HTTP status from the upstream is a
// transient failure worth retrying.
func transientStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// retryableError reports whether a transport-level error is transient.
func retryableError(err error) bool {
	if err == nil {
		return false
	}
	var providerErr ProviderError
	if errors.As(err, &providerErr) && providerErr.Retryable {
		return true
	}
	var providerErrPtr *ProviderError
	if errors.As(err, &providerErrPtr) && providerErrPtr != nil && providerErrPtr.Retryable {
		return true
	}
	s := strings.ToLower(err.Error())
	for _, frag := range []string{
		"connection reset", "connection refused", "connection closed",
		"unexpected eof", "broken pipe", "econnreset", "econnrefused",
		"timeout", "temporary", "transient", "upstream request timeout",
		"server gave http response to https client",
	} {
		if strings.Contains(s, frag) {
			return true
		}
	}
	return false
}

// retryableErrorText reports whether an upstream error message describes a
// transient saturation/overload condition worth retrying even when the HTTP
// status alone wouldn't classify it as transient. This catches gRPC-style
// errors (e.g. NIM's "ResourceExhausted: Worker local total request limit
// reached") that some backends deliver with a generic status or — in streaming
// mode — as a 200 SSE error event instead of a 4xx/5xx response. Such
// saturation errors must be absorbed here in the proxy so they never reach the
// client; the worker stays saturated only for a short while and a plain retry
// succeeds.
func retryableErrorText(s string) bool {
	l := strings.ToLower(s)
	for _, frag := range []string{
		"resourceexhausted", "resource exhausted",
		"rate limit", "too many requests", "overloaded", "overload",
		"worker busy", "worker saturated", "capacity exceeded",
	} {
		if strings.Contains(l, frag) {
			return true
		}
	}
	return false
}

// upstreamFaultText reports whether an upstream error body describes a
// backend-side fault that arrives with a client-error status although nothing
// in our request caused it. NIM answers a cluster-internal condition — a
// function flipped to DEGRADED — with
//
//	400 {"detail":"Function id '…': DEGRADED function cannot be invoked"}
//
// Classified by status alone such a response is a permanent client error:
// no retry, no strategy fallback, straight back to the client — for a fault
// that usually clears itself moments later. Matching on the body absorbs it
// here, while genuine client errors (invalid params, unknown model, oversized
// payload) keep failing immediately because their bodies never carry these
// fragments.
func upstreamFaultText(s string) bool {
	l := strings.ToLower(s)
	for _, frag := range []string{
		"degraded function", "cannot be invoked",
	} {
		if strings.Contains(l, frag) {
			return true
		}
	}
	return false
}

// faultTag labels a retryable upstream response for the log: "transient" when
// the status is transient by itself (or saturation/5xx), "upstream fault" when
// only the body reveals the backend cause behind a client-error status.
func faultTag(isUpstreamFault, isSaturation, isServerError, statusTransient bool) string {
	if statusTransient || isSaturation || isServerError {
		return "transient"
	}
	if isUpstreamFault {
		return "upstream fault"
	}
	return "transient"
}

// isStreamingRequest reports whether the chat request asked for a stream.
func isStreamingRequest(body []byte) bool {
	var req struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &req)
	return req.Stream
}

// routeModel picks the provider serving the requested model ID. Exact model
// catalog match wins; a "<provider>/<model>" prefixed id is also honored.
// Virtual meta-model providers are never routed directly — they synthesize
// their catalog from strategies and have no real upstream.
func (p *Proxy) routeModel(model string) (*Provider, string) {
	for i := range p.cfg.Providers {
		prov := &p.cfg.Providers[i]
		if prov.isVirtual() {
			continue
		}
		if p.providerModelSet(*prov)[model] {
			return prov, model
		}
	}
	// Fallback: "<provider>/<model>" prefix routing.
	if idx := strings.IndexByte(model, '/'); idx > 0 {
		prefix := model[:idx]
		for i := range p.cfg.Providers {
			prov := &p.cfg.Providers[i]
			if prov.ID == prefix && !prov.isVirtual() {
				return prov, model[idx+1:]
			}
		}
	}
	return nil, model
}

// getModelContextWindow returns the context window for a given model ID.
// It searches through all providers' model catalogs to find the model's context window.
func (p *Proxy) getModelContextWindow(modelID string) int {
	for _, prov := range p.cfg.Providers {
		if prov.isVirtual() {
			continue
		}
		infos := p.providerModelInfo(prov)
		for _, m := range infos {
			if m.ID == modelID {
				return m.ContextWindow
			}
		}
	}
	return 0
}

// handleShips serves GET /v1/ships — the per-ship usage/status statistics.
func (p *Proxy) handleShips(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "method not allowed")
		return
	}
	writeJSON(w, map[string]any{"ships": p.tracker.snapshot()})
}

// handleChat serves POST /v1/chat/completions. It routes to the provider that
// serves the requested model, retries transient upstream failures (incl.
// gRPC-style saturation errors such as ResourceExhausted, which are absorbed
// here and never reach the client), and pipes the SSE stream through (catching
// mid-stream breaks with a clean error event).
func (p *Proxy) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, 400, "read body: "+err.Error())
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, 400, "invalid json: "+err.Error())
		return
	}

	// Get session ID for strategy affinity
	sessionID := r.Header.Get("X-Session-Id")
	if sessionID == "" {
		sessionID = r.Header.Get("x-opencode-session")
	}

	// Check if the model is a strategy
	strat := p.getStrategyForModel(req.Model)
	var prov *Provider
	var upstreamModel string
	var effectiveLimit int
	var actualModelContextWindow int

	if strat != nil {
		// Route through strategy
		chosenModel, chosenProv, err := p.routeStrategyModel(strat, sessionID, req.Model)
		if err != nil {
			writeErr(w, 503, err.Error())
			return
		}
		prov = chosenProv
		upstreamModel = chosenModel
		// Get the actual model's context window from the config strategy
		var modelInfo *config.ModelProxyStrategyModel
		for _, s := range p.cfg.Strategies {
			if s.ID == strat.Name {
				modelInfo = s.GetModelByID(chosenModel)
				break
			}
		}
		if modelInfo != nil {
			actualModelContextWindow = modelInfo.ContextWindow
		}
		effectiveLimit = actualModelContextWindow
		if effectiveLimit == 0 {
			effectiveLimit = strat.EffectiveLimit
		}
	} else {
		// Direct provider routing — real models are never intercepted by a
		// strategy; their context limit comes from the upstream catalog.
		prov, upstreamModel = p.routeModel(req.Model)
		if prov == nil {
			writeErr(w, 400, fmt.Sprintf("model %q not served by any configured model-proxy provider", req.Model))
			return
		}
		// For direct routing, get the model's context window from provider info
		actualModelContextWindow = p.getModelContextWindow(upstreamModel)
		effectiveLimit = actualModelContextWindow
	}

	// Set X-Context-Limit header for opencode (use actual model's context window)
	if effectiveLimit > 0 {
		w.Header().Set("X-Context-Limit", fmt.Sprintf("%d", effectiveLimit))
	}

	ship := shipFromRequest(r.Header.Get("Authorization"))
	streaming := isStreamingRequest(body)
	if streaming {
		p.forwardChatStreamBackend(w, r, prov, upstreamModel, body, ship, req.Model, effectiveLimit, sessionID)
	} else {
		p.forwardChatUnary(w, r, prov, upstreamModel, body, ship, req.Model, effectiveLimit, sessionID)
	}
}

// waitForSaturationGate blocks new work until the provider's recorded cooldown expires.
func (p *Proxy) waitForSaturationGate(ctx context.Context, provID string) bool {
	p.satMu.Lock()
	st := p.sat[provID]
	p.satMu.Unlock()
	if st == nil {
		return true
	}
	wait := time.Until(st.cooldownUntil)
	if wait <= 0 {
		return true
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// clearSaturation clears the saturation state for a provider on success.
func (p *Proxy) clearSaturation(provID string) {
	p.satMu.Lock()
	delete(p.sat, provID)
	p.satMu.Unlock()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": msg}})
}
