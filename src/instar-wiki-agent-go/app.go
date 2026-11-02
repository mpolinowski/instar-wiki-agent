package main

import (
	"context"
	"errors"

	"instar-wiki-agent-go/core"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// App is the Wails shell: it binds StreamQuery (and, in later phases,
// StopQuery and ResolveApproval) and pushes core.AgentEvent objects to the
// frontend over the frozen event name. Design rule 1: all agent logic
// lives in core/ — this file stays a thin, ~100-line surface.
type App struct {
	ctx   context.Context
	agent *core.Agent
}

// NewApp creates the app. Phase 1: the engine is built with the default
// (English) wiki endpoints; the per-run endpoint choice arrives with the
// evaluator in Phase 3 (the single source of truth is the evaluator
// decision, §4.4).
func NewApp() *App {
	return &App{
		agent: core.NewAgent(
			core.NewLlmClient(core.DefaultBaseURL, core.DefaultAPIKey),
			core.NewSearchTool(core.SearchAPIEN, core.WikiBaseEN),
		),
	}
}

// startup is called when the app starts. The context is saved so the
// runtime methods (EventsEmit) can be called from bound methods.
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
}

// StreamQuery is the frozen IPC contract (§4.3): start one turn and return
// immediately; progress arrives as core.AgentEvent on event name
// core.EventName ("wiki-agent/event"). The single-run guard (plan §4.3)
// lands in Phase 4 together with the real run context + cancellation;
// today this stub still honors the "return immediately" shape.
func (a *App) StreamQuery(query string) error {
	if a.ctx == nil {
		return errors.New("app not started yet")
	}
	if query == "" {
		return errors.New("query must not be empty")
	}
	// The emit callback is the ONLY channel from engine to UI — never a
	// return value (design rule 3).
	emit := func(ev core.AgentEvent) {
		wailsruntime.EventsEmit(a.ctx, core.EventName, ev)
	}
	go func() {
		if err := a.agent.RunStream(query, emit); err != nil {
			emit(core.ErrorEvent(err.Error()))
		}
	}()
	return nil
}
