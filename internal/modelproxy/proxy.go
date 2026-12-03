// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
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
	if p.backends.Get(prov.ID) != nil {
		if streaming {
			p.forwardChatStreamBackend(w, r, prov, upstreamModel, body, ship, req.Model, effectiveLimit, sessionID)
		} else {
			p.forwardChatUnary(w, r, prov, upstreamModel, body, ship, req.Model, effectiveLimit, sessionID)
		}
		return
	}
	p.forwardChat(w, r, prov, upstreamModel, body, streaming, ship, req.Model, effectiveLimit, sessionID)
}

// forwardChat performs the (possibly retried) upstream chat request and
// records the outcome in the per-ship tracker.
func (p *Proxy) forwardChat(w http.ResponseWriter, r *http.Request, prov *Provider, model string, body []byte, streaming bool, ship, requestedModel string, effectiveLimit int, sessionID string) {
	p.logf("route: ship=%s requested=%s model=%s provider=%s", ship, requestedModel, model, prov.ID)
	// Timeouts: streaming and non-streaming need different strategies.
	// Non-streaming: overall deadline is fine (use provider timeout).
	// Streaming: NO overall timeout on the client (would cut off long streams).
	//   Use connect timeout + response header timeout; rely on r.Context() for
	//   client disconnect, and per-read idle watchdog for hung streams.
	// Provider.Timeout is used for non-streaming overall deadline.
	nonStreamTimeout := time.Duration(prov.Timeout)
	if nonStreamTimeout <= 0 {
		if prov.Type == "opencode-zen" {
			nonStreamTimeout = 15 * time.Second
		} else {
			nonStreamTimeout = 30 * time.Second
		}
	}
	// Connect timeout (time to establish TCP connection)
	connectTimeout := 10 * time.Second
	// Response header timeout (time from connect to first byte of response headers)
	responseHeaderTimeout := 30 * time.Second
	if prov.ResponseHeaderTimeout > 0 {
		responseHeaderTimeout = prov.ResponseHeaderTimeout
	}

	// Non-streaming client with overall timeout
	nonStreamClient := &http.Client{
		Timeout: nonStreamTimeout,
	}
	// Streaming client with NO overall timeout - uses Transport with
	// connect timeout and response header timeout only
	streamTransport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   connectTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ResponseHeaderTimeout: responseHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
	}
	streamClient := &http.Client{
		Transport: streamTransport,
		// No Timeout - for streaming we rely on r.Context() and idle watchdog
	}
	attempts := prov.MaxRetries + 1
	// Ensure at least one retry (2 attempts) for strategy routes so that 5xx fallback works
	if p.getStrategyForModel(requestedModel) != nil && attempts < 2 {
		attempts = 2
	}

	buildReq := func() (*http.Request, io.Reader, error) {
		payload := body
		if model != "" {
			// Re-write the model field to the upstream model id (identity for
			// catalog matches; strips any "<provider>/" prefix in fallback mode).
			var m map[string]any
			if err := json.Unmarshal(body, &m); err != nil {
				return nil, nil, err
			}
			m["model"] = model
			raw, err := json.Marshal(m)
			if err != nil {
				return nil, nil, err
			}
			payload = raw
		}
		// Inject zen tools for body gate if this is an opencode-zen provider and tools missing
		if prov.Type == "opencode-zen" || strings.HasPrefix(prov.ID, "zen-") {
			payload, _ = ensureZenTools(payload)
		}
		upstreamReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, prov.BaseURL+"/chat/completions", bytes.NewReader(payload))
		if err != nil {
			return nil, nil, err
		}
		upstreamReq.Header.Set("Content-Type", "application/json")
		if prov.APIKey != "" {
			upstreamReq.Header.Set("Authorization", "Bearer "+prov.APIKey)
		}
		// Stamp any provider-configured headers (e.g. a User-Agent override for
		// upstreams like OpenCode Zen that validate the client to grant
		// anonymous/free capacity). Passes the original client request so
		// client-supplied identity (session id) can be forwarded to Zen.
		prov.applyUpstreamHeaders(upstreamReq, r)
		return upstreamReq, bytes.NewReader(payload), nil
	}

	var lastErr error
	retries := 0
	writeHeaders := true
	headersCommitted := false
	skipSaturationWait := false // skip waitForSaturationGate after recording saturation for retry
	startTime := time.Now()
	rerouteStrategy := func(strat *StrategyState, attempt *int) bool {
		oldModel := model
		var oldBreaker *CircuitBreakerState
		oldBreakerState := CircuitBreakerClosed
		oldBreakerChange := time.Time{}
		strat.mu.Lock()
		if cb := strat.CircuitBreakers[oldModel]; cb != nil {
			oldBreaker = cb
			cb.mu.Lock()
			oldBreakerState = cb.State
			oldBreakerChange = cb.LastStateChange
			cb.State = CircuitBreakerOpen
			cb.LastStateChange = time.Now()
			cb.mu.Unlock()
		}
		strat.mu.Unlock()
		newModel, newProv, err := p.routeStrategyModel(strat, sessionID, requestedModel)
		if err != nil || newProv == nil || newModel == oldModel {
			if oldBreaker != nil {
				oldBreaker.mu.Lock()
				oldBreaker.State = oldBreakerState
				oldBreaker.LastStateChange = oldBreakerChange
				oldBreaker.mu.Unlock()
			}
			p.logf("%s/%s: no alternative model available in strategy %s", ship, prov.ID, strat.Name)
			return false
		}
		p.logf("%s/%s: switched to model %s (provider %s) for retry", ship, prov.ID, newModel, newProv.ID)
		model, prov = newModel, newProv
		nonStreamTimeout = time.Duration(prov.Timeout)
		if nonStreamTimeout <= 0 {
			if prov.Type == "opencode-zen" {
				nonStreamTimeout = 15 * time.Second
			} else {
				nonStreamTimeout = 30 * time.Second
			}
		}
		nonStreamClient = &http.Client{Timeout: nonStreamTimeout}
		responseHeaderTimeout = 30 * time.Second
		if prov.ResponseHeaderTimeout > 0 {
			responseHeaderTimeout = prov.ResponseHeaderTimeout
		}
		streamTransport = &http.Transport{
			DialContext: (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext,
			ResponseHeaderTimeout: responseHeaderTimeout,
			ExpectContinueTimeout: 1 * time.Second,
			IdleConnTimeout: 90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		}
		streamClient = &http.Client{Transport: streamTransport}
		var modelInfo *config.ModelProxyStrategyModel
		for _, s := range p.cfg.Strategies {
			if s.ID == strat.Name {
				modelInfo = s.GetModelByID(newModel)
				break
			}
		}
		if modelInfo != nil {
			effectiveLimit = modelInfo.ContextWindow
		}
		if effectiveLimit == 0 {
			effectiveLimit = strat.EffectiveLimit
		}
		if effectiveLimit > 0 {
			w.Header().Set("X-Context-Limit", fmt.Sprintf("%d", effectiveLimit))
		}
		*attempt = 0
		retries = 0
		writeHeaders = true
		skipSaturationWait = false
		return true
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		// Wait for saturation gate (global cooldown per provider), unless we just
		// recorded saturation and are about to retry (we already slept RetryDelayMS)
		if !skipSaturationWait {
			if !p.waitForSaturationGate(r.Context(), prov.ID) {
				p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
				writeErr(w, 503, fmt.Sprintf("provider %s saturated, request cancelled", prov.ID))
				return
			}
		}
		skipSaturationWait = false // reset for next iteration

		upstreamReq, _, buildErr := buildReq()
		if buildErr != nil {
			writeErr(w, 400, "build upstream request: "+buildErr.Error())
			return
		}
		// Use appropriate client for streaming vs non-streaming
		var resp *http.Response
		var respErr error
		if streaming {
			resp, respErr = streamClient.Do(upstreamReq)
		} else {
			resp, respErr = nonStreamClient.Do(upstreamReq)
		}
		if respErr != nil {
			lastErr = respErr
			if attempt < attempts && retryableError(respErr) {
				p.logf("%s/%s: transport error (attempt %d/%d): %v — retrying", ship, prov.ID, attempt, attempts, respErr)
				retries++
				time.Sleep(time.Duration(prov.RetryDelayMS) * time.Millisecond)
				continue
			}
			p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
			if strat := p.getStrategyForModel(requestedModel); strat != nil {
				p.recordStrategyMetrics(strat, model, time.Since(startTime), 0, respErr)
				p.checkCircuitBreaker(strat, model)
			}
			writeErr(w, 502, fmt.Sprintf("upstream %s: %v", prov.ID, respErr))
			return
		}

		if resp.StatusCode >= 400 {
			// Read the error body once for logging; retry transient statuses,
			// gRPC-style saturation errors (e.g. ResourceExhausted) that some
			// backends return with a generic status, and backend faults that
			// arrive with a client-error status (upstreamFaultText).
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			isSaturation := resp.StatusCode == http.StatusTooManyRequests || retryableErrorText(string(errBody))
			isServerError := resp.StatusCode >= 500 && resp.StatusCode < 600
			isUpstreamFault := upstreamFaultText(string(errBody))
			if (isUpstreamFault || resp.StatusCode == http.StatusNotFound) && attempts < 2 {
				// A direct (non-strategy) route with the default budget of a
				// single attempt would hand the fault straight back to the
				// client; lift it to one retry. Bounded at 2 on purpose: the
				// same condition repeating must not grow the budget.
				attempts = 2
				p.logf("%s/%s: HTTP %d on attempt 1 — extending budget to 2 attempts", ship, prov.ID, resp.StatusCode)
			}
			if attempt < attempts && (transientStatus(resp.StatusCode) || isSaturation || isUpstreamFault || resp.StatusCode == http.StatusNotFound) {
				if isSaturation {
					p.recordSaturation(prov, resp)
					skipSaturationWait = true // we're about to sleep RetryDelayMS, skip next waitForSaturationGate
				}
				// If this request was routed through a strategy and we hit saturation/429, a 5xx
				// server error or an upstream fault reported with a client-error status,
				// immediately re-route to the next model in the strategy instead of
				// retrying the same failing provider multiple times.
				strat := p.getStrategyForModel(requestedModel)
				shouldReroute := (isSaturation || isServerError || isUpstreamFault || resp.StatusCode == http.StatusNotFound) && strat != nil
				if shouldReroute {
					if isSaturation {
						p.logf("%s/%s: saturation on model %s — re-routing to next model in strategy %s", ship, prov.ID, model, strat.Name)
					} else if resp.StatusCode == http.StatusNotFound {
						p.logf("%s/%s: 404 on model %s — re-routing to next model in strategy %s", ship, prov.ID, model, strat.Name)
					} else if isServerError {
						p.logf("%s/%s: server error %d on model %s — re-routing to next model in strategy %s", ship, prov.ID, resp.StatusCode, model, strat.Name)
					} else {
						p.logf("%s/%s: upstream fault reported as HTTP %d on model %s — re-routing to next model in strategy %s", ship, prov.ID, resp.StatusCode, model, strat.Name)
					}
					// Force circuit breaker open for this model so routeStrategyModel skips it
					strat.mu.Lock()
					if cb := strat.CircuitBreakers[model]; cb != nil {
						cb.mu.Lock()
						cb.State = CircuitBreakerOpen
						cb.LastStateChange = time.Now()
						cb.mu.Unlock()
					}
					strat.mu.Unlock()
					// Re-route to next available model in strategy
					newModel, newProv, err := p.routeStrategyModel(strat, sessionID, requestedModel)
					if err == nil && newProv != nil && newModel != model {
						p.logf("%s/%s: switched to model %s (provider %s) for retry", ship, prov.ID, newModel, newProv.ID)
						model = newModel
						prov = newProv
						// Recreate HTTP clients with new provider's settings
						if prov.Type == "opencode-zen" {
							nonStreamTimeout = 15 * time.Second
						} else {
							nonStreamTimeout = 30 * time.Second
						}
						nonStreamTimeout = time.Duration(prov.Timeout)
						// Recreate non-streaming client
						nonStreamClient = &http.Client{Timeout: nonStreamTimeout}
						// Response header timeout
						responseHeaderTimeout = 30 * time.Second
						if prov.ResponseHeaderTimeout > 0 {
							responseHeaderTimeout = prov.ResponseHeaderTimeout
						}
						// Recreate streaming transport and client
						streamTransport = &http.Transport{
							DialContext: (&net.Dialer{
								Timeout:   connectTimeout,
								KeepAlive: 30 * time.Second,
							}).DialContext,
							ResponseHeaderTimeout: responseHeaderTimeout,
							ExpectContinueTimeout: 1 * time.Second,
							IdleConnTimeout:       90 * time.Second,
							TLSHandshakeTimeout:   10 * time.Second,
						}
						streamClient = &http.Client{Transport: streamTransport}
						// Update effective limit for new model
						var modelInfo *config.ModelProxyStrategyModel
						for _, s := range p.cfg.Strategies {
							if s.ID == strat.Name {
								modelInfo = s.GetModelByID(newModel)
								break
							}
						}
						if modelInfo != nil {
							effectiveLimit = modelInfo.ContextWindow
						}
						if effectiveLimit == 0 {
							effectiveLimit = strat.EffectiveLimit
						}
						if effectiveLimit > 0 {
							w.Header().Set("X-Context-Limit", fmt.Sprintf("%d", effectiveLimit))
						}
						// Reset attempt to allow full retry budget for new model
						attempt = 0 // will be incremented to 1 by loop
						retries = 0
						writeHeaders = true
						skipSaturationWait = false
						continue
					}
					p.logf("%s/%s: no alternative model available in strategy %s", ship, prov.ID, strat.Name)
				}
				p.logf("%s/%s: %s HTTP %d (attempt %d/%d): %.300s — retrying", ship, prov.ID, faultTag(isUpstreamFault, isSaturation, isServerError, transientStatus(resp.StatusCode)), resp.StatusCode, attempt, attempts, string(errBody))
				retries++
				time.Sleep(time.Duration(prov.RetryDelayMS) * time.Millisecond)
				continue
			}
			if isSaturation {
				p.recordSaturation(prov, resp)
			}
			p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
			if strat := p.getStrategyForModel(requestedModel); strat != nil {
				p.recordStrategyMetrics(strat, model, time.Since(startTime), 0, fmt.Errorf("HTTP %d", resp.StatusCode))
				p.checkCircuitBreaker(strat, model)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(resp.StatusCode)
			if len(errBody) > 0 {
				_, _ = w.Write(errBody)
			} else {
				writeJSON(w, map[string]any{"error": map[string]any{"message": fmt.Sprintf("upstream %s returned HTTP %d", prov.ID, resp.StatusCode)}})
			}
			return
		}

		// Success — clear saturation state
		p.clearSaturation(prov.ID)

		if streaming {
			usage, failed, retryEarly, interruptedEarly := p.pipeSSE(w, resp, writeHeaders, &headersCommitted, attempt < attempts, attempt == 1 && attempts <= 1, prov, ship)
			if retryEarly {
				if interruptedEarly {
					if strat := p.getStrategyForModel(requestedModel); strat != nil {
						failedProvider := prov.ID
						failedRetries := retries
						p.recordStrategyMetrics(strat, model, time.Since(startTime), 0, fmt.Errorf("upstream stream interrupted before content"))
						p.checkCircuitBreaker(strat, model)
						if rerouteStrategy(strat, &attempt) {
							p.tracker.record(ship, failedProvider, requestedModel, usage, failedRetries, true)
							continue
						}
					}
				}
				if attempts < 2 {
					// A pre-content failure on a single-attempt budget gets one
					// bounded extra attempt; a repeat on attempt 2 cannot extend it.
					attempts = 2
					p.logf("%s/%s: pre-content stream failure on attempt 1 — extending budget to 2 attempts", ship, prov.ID)
				}
				p.logf("%s/%s: retryable streamed error before content (attempt %d/%d) — retrying", ship, prov.ID, attempt, attempts)
				retries++
				writeHeaders = true
				time.Sleep(time.Duration(prov.RetryDelayMS) * time.Millisecond)
				continue
			}
			var streamErr error
			if failed {
				streamErr = fmt.Errorf("upstream stream failed or was interrupted")
			}
			p.tracker.record(ship, prov.ID, requestedModel, usage, retries, failed)
			if strat := p.getStrategyForModel(requestedModel); strat != nil {
				tokens := 0
				if usage != nil {
					tokens = int(usage.PromptTokens + usage.CompletionTokens)
				}
				p.recordStrategyMetrics(strat, model, time.Since(startTime), tokens, streamErr)
				if failed {
					p.checkCircuitBreaker(strat, model)
				}
			}
		} else {
			bodyBytes, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
				if strat := p.getStrategyForModel(requestedModel); strat != nil {
					p.recordStrategyMetrics(strat, model, time.Since(startTime), 0, err)
					p.checkCircuitBreaker(strat, model)
				}
				writeErr(w, 502, fmt.Sprintf("upstream %s: read response: %v", prov.ID, err))
				return
			}
			usage := extractUsage(bodyBytes)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(bodyBytes)
			p.tracker.record(ship, prov.ID, requestedModel, usage, retries, false)
			if strat := p.getStrategyForModel(requestedModel); strat != nil {
				tokens := 0
				if usage != nil {
					tokens = int(usage.PromptTokens + usage.CompletionTokens)
				}
				p.recordStrategyMetrics(strat, model, time.Since(startTime), tokens, nil)
			}
		}
		return
	}
	p.tracker.record(ship, prov.ID, requestedModel, nil, retries, true)
	if strat := p.getStrategyForModel(requestedModel); strat != nil {
		p.recordStrategyMetrics(strat, model, time.Since(startTime), 0, lastErr)
		p.checkCircuitBreaker(strat, model)
	}
	writeErr(w, 502, fmt.Sprintf("upstream %s: %v", prov.ID, lastErr))
}

// extractUsage parses the usage object from a non-stream chat response body.
func extractUsage(body []byte) *Usage {
	var parsed struct {
		Usage Usage `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil
	}
	if parsed.Usage.PromptTokens == 0 && parsed.Usage.CompletionTokens == 0 {
		return nil
	}
	return &parsed.Usage
}

// extractStreamUsage parses the usage object from a single SSE data payload.
func extractStreamUsage(payload []byte) *Usage {
	return extractUsage(payload)
}

// waitForSaturationGate blocks until the provider's saturation cooldown
// expires. Returns true if the caller should proceed, false if the context
// was cancelled.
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

// recordSaturation updates the provider's saturation state based on the
// upstream response (Retry-After header, or default backoff).
func (p *Proxy) recordSaturation(prov *Provider, resp *http.Response) {
	retryAfter := parseRetryAfter(resp)
	if retryAfter <= 0 {
		retryAfter = time.Duration(prov.RetryDelayMS) * time.Millisecond
	}
	cooldownUntil := time.Now().Add(retryAfter)

	p.satMu.Lock()
	p.sat[prov.ID] = &saturationState{
		providerID:    prov.ID,
		cooldownUntil: cooldownUntil,
		retryAfter:    retryAfter,
	}
	p.satMu.Unlock()
	p.logf("provider %s saturated, cooldown until %v (retry-after=%v)", prov.ID, cooldownUntil, retryAfter)
}

// parseRetryAfter extracts the Retry-After header value in seconds or HTTP-date.
func parseRetryAfter(resp *http.Response) time.Duration {
	h := resp.Header.Get("Retry-After")
	if h == "" {
		return 0
	}
	// Try parsing as seconds (integer)
	if secs, err := strconv.Atoi(h); err == nil {
		return time.Duration(secs) * time.Second
	}
	// Try parsing as HTTP-date
	if t, err := http.ParseTime(h); err == nil {
		return time.Until(t)
	}
	return 0
}

// clearSaturation clears the saturation state for a provider on success.
func (p *Proxy) clearSaturation(provID string) {
	p.satMu.Lock()
	delete(p.sat, provID)
	p.satMu.Unlock()
}

// pipeSSE copies an SSE stream from the upstream response to the client,
// forwarding headers and catching a premature close (EOF without a [DONE]
// sentinel) with a clean error event so the client sees a structured failure
// instead of a truncated stream. It returns the accumulated token usage (from
// trailing usage chunks), whether the stream failed, and whether it aborted
// early with a retryable error.
//
// A pre-content retry is allowed only while no downstream response has
// been committed. The first keepalive or model event commits the response;
// every subsequent upstream failure is terminal and must not trigger another
// attempt.
//
// A saturation/overload error (e.g. NIM "ResourceExhausted: Worker local total
// request limit reached") that arrives as a streamed error event BEFORE any
// content chunk is NOT relayed: with canRetry set the attempt is aborted
// (retryEarly=true, no downstream response committed) so the caller can
// re-dial the request — the worker stays saturated
// only briefly and the retry succeeds. Such errors must never reach the client,
// which would otherwise treat them as hard failures. Mid-stream errors (after
// content) and errors once the retry budget is exhausted are passed through as
// structured error events.
//
// Backend faults reported in the body (upstreamFaultText — e.g. NIM's
// DEGRADED function, a condition that is never caused by our request) are
// treated the same way, with one extension: singleAttemptRetryOK permits one
// extra attempt for a pre-content backend fault or interrupted stream even when
// the configured budget is a single attempt. The caller bounds it
// (lifts attempts to 2), so a persistently broken upstream cannot turn this
// into a retry storm.
//
// When the retry budget is exhausted (canRetry=false) and a saturation error
// arrives in the stream, the proxy enters a keepalive hold: it sends SSE
// comment lines (": keepalive\n\n") every 3s while waiting for first content
// or provider recovery, up to HoldTimeoutMS (default 15s).
// After the timeout, the final error is relayed to the client. Pre-content non-comment events are buffered up to 1 MiB.
// The return values are usage, failed, retryEarly, and interruptedEarly.
func (p *Proxy) pipeSSE(w http.ResponseWriter, resp *http.Response, writeHeaders bool, headersCommitted *bool, canRetry, singleAttemptRetryOK bool, prov *Provider, ship string) (*Usage, bool, bool, bool) {
	defer resp.Body.Close()
	commitHeaders := func() {
		if *headersCommitted {
			return
		}
		if writeHeaders {
			for k, vv := range resp.Header {
				for _, v := range vv {
					w.Header().Add(k, v)
				}
			}
		}
		// The proxy injects keepalives and may retry with a different body;
		// an upstream Content-Length is therefore never valid downstream.
		w.Header().Del("Content-Length")
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		w.WriteHeader(resp.StatusCode)
		*headersCommitted = true
	}
	writeChunk := func(chunk string) {
		commitHeaders()
		_, _ = io.WriteString(w, chunk)
	}
	const maxPendingBytes = 1 << 20
	pendingLines := make([]string, 0, 4)
	pendingBytes := 0
	flushPending := func() {
		for _, line := range pendingLines {
			writeChunk(line + "\n")
		}
		pendingLines = pendingLines[:0]
		pendingBytes = 0
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	sawDone := false
	sawError := false
	sawContent := false
	responseController := http.NewResponseController(w)
	flush := func() {
		_ = responseController.Flush()
	}
	var usage *Usage
	var saturationErrorPayload string
	inKeepalive := false
	keepaliveStart := time.Time{}

	// Keepalive ticker for the pre-content stream and saturation hold. It is
	// driven from the main select loop (never a separate goroutine) because
	// http.ResponseWriter is not safe for concurrent use.
	keepaliveTicker := time.NewTicker(3 * time.Second)
	keepaliveC := keepaliveTicker.C
	stopKeepaliveTicker := func() {
		if keepaliveTicker != nil {
			keepaliveTicker.Stop()
			keepaliveTicker = nil
			keepaliveC = nil
		}
		inKeepalive = false
	}

	// Channel for scanner results
	type scanResult struct {
		line string
		err  error
	}
	scanCh := make(chan scanResult, 1)
	// done lets the producer below stop when pipeSSE returns early (retryable
	// error, keepalive timeout, …). Without it the goroutine could block forever
	// on the buffered scanCh send and leak one goroutine per aborted stream.
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(scanCh)
		for sc.Scan() {
			select {
			case scanCh <- scanResult{line: sc.Text(), err: nil}:
			case <-done:
				return
			}
		}
		select {
		case scanCh <- scanResult{line: "", err: sc.Err()}:
		case <-done:
		}
	}()

	for {
		select {
		case result, ok := <-scanCh:
			if !ok {
				// Complete structured errors with [DONE]. Pre-content events remain
				// buffered so an interrupted empty stream can be retried safely.
				if inKeepalive {
					p.logf("%s/%s: stream ended during keepalive hold, relaying saturation error", ship, prov.ID)
					flushPending()
					evt := map[string]any{"error": map[string]any{"message": saturationErrorPayload, "code": "rate_limit_exceeded"}}
					raw, _ := json.Marshal(evt)
					writeChunk("\ndata: " + string(raw) + "\n\n")
					writeChunk("data: [DONE]\n\n")
					flush()
					stopKeepaliveTicker()
					return usage, true, false, false
				}
				if !sawDone && !sawError {
					if !sawContent && !*headersCommitted && (canRetry || singleAttemptRetryOK) {
						stopKeepaliveTicker()
						return usage, true, true, true
					}
					p.logf("stream ended without [DONE] (err=%v) — emitting error event", result.err)
					flushPending()
					evt := map[string]any{"error": map[string]any{"message": "model-proxy: upstream stream interrupted before [DONE]", "code": "stream_interrupted"}}
					raw, _ := json.Marshal(evt)
					writeChunk("\ndata: " + string(raw) + "\n\n")
					writeChunk("data: [DONE]\n\n")
					flush()
					stopKeepaliveTicker()
					return usage, true, false, false
				}
				flushPending()
				if sawError && !sawDone {
					writeChunk("data: [DONE]\n\n")
				}
				flush()
				stopKeepaliveTicker()
				return usage, sawError, false, false
			}

			line := result.line
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "data:") {
				payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if payload == "[DONE]" {
					flushPending()
					sawDone = true
					stopKeepaliveTicker()
					writeChunk(line + "\n")
					flush()
					continue
				}
				if strings.HasPrefix(payload, "{") && strings.Contains(payload, "\"error\"") {
					retryable := retryableErrorText(payload)
					fault := upstreamFaultText(payload)
					if !sawContent && !*headersCommitted && (retryable || fault) && (canRetry || (fault && singleAttemptRetryOK)) {
						stopKeepaliveTicker()
						return nil, true, true, false
					}
					if !sawContent && !canRetry && retryable {
						flushPending()
						saturationErrorPayload = payload
						inKeepalive = true
						keepaliveStart = time.Now()
						continue
					}
					sawError = true
					stopKeepaliveTicker()
					flushPending()
					writeChunk(line + "\n\n")
					flush()
					continue
				}
				if strings.HasPrefix(payload, "{") {
					if strings.Contains(payload, "\"choices\"") {
						sawContent = true
						flushPending()
					}
					if u := extractStreamUsage([]byte(payload)); u != nil {
						usage = u
					}
				}
			}
			if !sawContent {
				// Upstream comments are transport-level keepalives, not model
				// output. Drop them; the proxy emits its own bounded-cadence
				// keepalive below. Also discard empty separators when no event
				// data is pending, so repeated comment frames cannot grow memory.
				if strings.HasPrefix(trimmed, ":") || (trimmed == "" && len(pendingLines) == 0) {
					continue
				}
				pendingBytes += len(line) + 1
				if pendingBytes > maxPendingBytes {
					p.logf("%s/%s: pre-content SSE buffer exceeded %d bytes", ship, prov.ID, maxPendingBytes)
					evt := map[string]any{"error": map[string]any{"message": "model-proxy: upstream sent too much data before model content", "code": "precontent_buffer_exceeded"}}
					raw, _ := json.Marshal(evt)
					writeChunk("data: " + string(raw) + "\n\n")
					writeChunk("data: [DONE]\n\n")
					flush()
					stopKeepaliveTicker()
					return usage, true, false, false
				}
				pendingLines = append(pendingLines, line)
			} else {
				writeChunk(line + "\n")
				if strings.TrimSpace(line) == "" {
					flush()
				}
			}
		case <-keepaliveC:
			// Keep the downstream SSE connection alive even while waiting for
			// the first model chunk. Committing a 200 response with a comment
			// does not prevent retries; headersCommitted spans retry attempts.
			if !inKeepalive && !sawContent {
				writeChunk(": keepalive\n\n")
				flush()
				continue
			}
			if !inKeepalive {
				stopKeepaliveTicker()
				continue
			}
			if time.Since(keepaliveStart) >= time.Duration(prov.HoldTimeoutMS)*time.Millisecond {
				// Keepalive timeout reached — emit the buffered saturation error
				p.logf("%s/%s: keepalive hold timeout (%dms) reached, relaying saturation error", ship, prov.ID, prov.HoldTimeoutMS)
				evt := map[string]any{"error": map[string]any{
					"message": saturationErrorPayload,
					"code":    "rate_limit_exceeded",
				}}
				raw, _ := json.Marshal(evt)
				writeChunk("\ndata: " + string(raw) + "\n\n")
				writeChunk("data: [DONE]\n\n")
				flush()
				sawDone = true
				sawError = true
				stopKeepaliveTicker()
				return usage, true, false, false
			}
			// Send keepalive comment
			flushPending()
			writeChunk(": keepalive\n\n")
			flush()
		}
	}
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
