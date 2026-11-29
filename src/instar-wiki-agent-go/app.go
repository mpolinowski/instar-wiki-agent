package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"instar-wiki-agent-go/core"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// App is the Wails shell: it binds StreamQuery, ResolveApproval, StopQuery
// and OpenURL and
// pushes core.AgentEvent objects to the frontend over the frozen event name.
// Design rule 1: all agent logic lives in core/ — this file stays a thin,
// ~150-line surface.
//
// (Phase 4: also derives StopQuery + shutdown cancellation and the
// single-run guard from the app context.)
type App struct {
	ctx   context.Context
	agent *core.Agent

	// runSlot — the single-run guard (step 13; same observable semantics as
	// the Rust track's RunSlot). The slot is claimed on start and released
	// by the run's OWN goroutine on completion, so a destroyed webview can
	// never wedge it — and rejection, never abort: the in-flight run keeps
	// going untouched when a second call is refused.
	mu     sync.Mutex
	runCtx context.Context
	cancel context.CancelFunc
}

// NewApp creates the app. The engine carries both language pairs; the
// per-run pair is the evaluator's decision (single source of truth, §4.4).
//
// Phase 8 (step 2): the LLM endpoint/model and the camera Settings are NOT
// taken here. The shell loads a FRESH Settings per StreamQuery call and applies
// them (spec §Step 2 — config is per-call, never a boot-time snapshot). A
// placeholder LLM is installed so the engine is never nil; StreamQuery
// overrides it with the loaded values.
func NewApp() *App {
	return &App{
		agent: core.NewAgent(core.NewLlmClient(core.DefaultBaseURL, core.DefaultAPIKey)),
	}
}

// applySettings wires a freshly loaded Settings into the engine for the run
// that just claimed the slot (Phase 8, spec §Step 2): the camera + response
// length for investigateDevice, and the LLM endpoint + model. A valid
// Settings always carries a non-empty LLM BaseURL (it is a required env var),
// so the guard is a safety net, not a live path.
func (a *App) applySettings(s *core.Settings) {
	a.agent.Settings = s
	if s.LLM.BaseURL != "" {
		a.agent.LLM = core.NewLlmClientWithModel(s.LLM.BaseURL, s.LLM.APIKey, s.LLM.Model)
	}
}

// startup is called when the app starts. The context is saved so the
// runtime methods (EventsEmit) can be called from bound methods — and
// because the run context derives from it, app shutdown cancels the run.
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
}

// shutdown — Wails calls this on exit (with the app context); an
// in-flight run is cancelled (step 13) so its goroutine + slot are
// released promptly.
func (a *App) shutdown(_ context.Context) {
	a.mu.Lock()
	cancel := a.cancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// StopQuery cancels the in-flight run (step 13). The cancellation itself
// surfaces as the run's terminal error event — the engine's in-flight
// LLM call fails on the cancelled context. This method never emits:
// events are the engine's channel, return values are the caller's.
// (No Rust-track equivalent — Tauri has no stop command; semantics:
// cancel, keep the slot until the run's goroutine releases it.)
func (a *App) StopQuery() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runCtx == nil {
		return errors.New("no query is running")
	}
	a.cancel()
	return nil
}

// StreamQuery is the frozen IPC contract (§4.3, step 13): start one turn
// and return immediately; progress arrives as core.AgentEvent on event
// name core.EventName ("wiki-agent/event").
//
// Single-run guard: a second call is REFUSED (Rust-track Busy text,
// verbatim) and the in-flight run keeps going. The run derives a
// cancellable context from the app context and releases its slot from
// inside its own goroutine.
func (a *App) StreamQuery(query string) error {
	if a.ctx == nil {
		return errors.New("app not started yet")
	}
	if query == "" {
		return errors.New("query must not be empty")
	}

	a.mu.Lock()
	if a.runCtx != nil {
		a.mu.Unlock()
		return errors.New("a query is already running; please wait for it to finish")
	}
	runCtx, cancel := context.WithCancel(a.ctx)
	a.runCtx = runCtx
	a.cancel = cancel
	a.mu.Unlock()

	// Phase 8 (spec §Step 2): load a FRESH Settings for this run and wire them
	// into the engine — camera + response length for investigateDevice, and
	// the LLM endpoint + model. Loading happens WHILE THIS CALLER HOLDS THE
	// SLOT, so a concurrent call can never observe a half-applied engine and an
	// in-flight run is never touched. A broken .env fails here with Python's
	// verbatim get_settings() message — never a silent default. The run never
	// starts, so we release the slot we just claimed; we ARE the claimer and
	// the run's goroutine has not started, so synchronous release is safe.
	s, cfgErr := core.LoadSettings()
	if cfgErr != nil {
		var ce *core.ConfigError
		if errors.As(cfgErr, &ce) {
			cfgErr = errors.New(ce.Message)
		}
		cancel()
		a.mu.Lock()
		if a.runCtx == runCtx { // only this claim releases its own slot
			a.runCtx, a.cancel = nil, nil
		}
		a.mu.Unlock()
		return cfgErr
	}
	a.applySettings(s)

	// The emit callback is the ONLY channel from engine to UI — never a
	// return value (design rule 3).
	emit := func(ev core.AgentEvent) {
		wailsruntime.EventsEmit(a.ctx, core.EventName, ev)
	}
	go func() {
		defer func() {
			cancel()
			a.mu.Lock()
			if a.runCtx == runCtx { // only this run's goroutine releases its own slot
				a.runCtx, a.cancel = nil, nil
			}
			a.mu.Unlock()
		}()
		if err := a.agent.RunStream(runCtx, query, emit); err != nil {
			emit(core.ErrorEvent(err.Error()))
		}
	}()
	return nil
}

// ResolveApproval is the step-4 IPC entry point for the decision the UI
// renders from an "approval" event: approve/reject the parked plan by id
// and receive the continuation (events flow over core.EventName, exactly
// as for StreamQuery).
//
// Same single-run guard as StreamQuery — go_migration.md L1059-1060: "one
// run at a time, including ACROSS a decision": a parked run and its resume
// share the one slot, so nothing can double-execute a parked plan. The
// guard is claim-then-launch: the decision (approve/reject) is the ONLY
// validation the shell does here; the gate for a bad decision string, the
// cue, the execution and the continuation all live in core.Resume, whose
// failures are EVENTS, never return values.
func (a *App) ResolveApproval(planID, decision string) error {
	if a.ctx == nil {
		return errors.New("app not started yet")
	}
	if planID == "" {
		return errors.New("plan id must not be empty")
	}

	a.mu.Lock()
	if a.runCtx != nil {
		a.mu.Unlock()
		return errors.New("a query is already running; please wait for it to finish")
	}
	runCtx, cancel := context.WithCancel(a.ctx)
	a.runCtx = runCtx
	a.cancel = cancel
	a.mu.Unlock()

	// Fresh settings for the run (same rule as StreamQuery, spec §Step 2):
	// the LLM endpoint + the camera the approved plan would be executed
	// against. A broken .env fails BEFORE any event is emitted; claimer
	// releases, goroutine not yet started — synchronous release is safe.
	s, cfgErr := core.LoadSettings()
	if cfgErr != nil {
		var ce *core.ConfigError
		if errors.As(cfgErr, &ce) {
			cfgErr = errors.New(ce.Message)
		}
		cancel()
		a.mu.Lock()
		if a.runCtx == runCtx {
			a.runCtx, a.cancel = nil, nil
		}
		a.mu.Unlock()
		return cfgErr
	}
	a.applySettings(s)

	emit := func(ev core.AgentEvent) {
		wailsruntime.EventsEmit(a.ctx, core.EventName, ev)
	}
	go func() {
		defer func() {
			cancel()
			a.mu.Lock()
			if a.runCtx == runCtx {
				a.runCtx, a.cancel = nil, nil
			}
			a.mu.Unlock()
		}()
		a.agent.Resume(runCtx, planID, decision, emit) // failures are events, never a returned error
	}()
	return nil
}

// OpenURL opens a cited wiki URL in the SYSTEM browser (step 14; parity
// with the Rust track's open_url, which uses the opener plugin). The
// webview is the only caller and is not a place we trust with arbitrary
// URL schemes, so anything that is not http(s) is refused before it
// reaches the opener.
func (a *App) OpenURL(u string) error {
	if a.ctx == nil {
		return errors.New("app not started yet")
	}
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		return fmt.Errorf("Refused: only http(s) URLs may be opened (got %s)", u)
	}
	wailsruntime.BrowserOpenURL(a.ctx, u) // fire-and-forget; returns nothing
	return nil
}
