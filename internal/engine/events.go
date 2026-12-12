package engine

import (
	"context"
	"maps"
	"slices"

	p "clivm/internal/protocol"
)

const maxEvents = 1024

func (e *Executor) after(since uint64) []p.ObservedEvent {
	var out []p.ObservedEvent
	for _, ev := range e.history {
		if ev.Seq > since {
			ev.Fields = maps.Clone(ev.Fields)
			out = append(out, ev)
		}
	}
	return out
}

func (e *Executor) Events(ctx context.Context, since uint64) p.EventsResponse {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.drain(ctx, "", nil)
	return p.EventsResponse{SessionID: e.session.Identity.SessionID, Epoch: e.session.Identity.Epoch, Cursor: e.session.EventCursor, Events: e.after(since)}
}

func attribute(ev *p.ObservedEvent, id string) {
	if ev.Attribution != "" && ev.Attribution != p.AttrUnknown {
		return
	}
	switch {
	case ev.ActionID != "" && (id == "" || ev.ActionID == id):
		ev.Attribution = p.AttrDirect
	case ev.ActionID != "":
		ev.Attribution = p.AttrBackground
	case id != "" && ev.Fields["action_id"] == id:
		ev.Attribution = p.AttrCorrelated
	case ev.Fields["action_id"] != "":
		ev.Attribution = p.AttrBackground
	case id != "":
		ev.Attribution = p.AttrTemporal
	default:
		ev.Attribution = p.AttrBackground
	}
}

type drainFunc func(context.Context, uint64, uint64) ([]p.ObservedEvent, uint64, error)

func (e *Executor) drain(ctx context.Context, id string, obs *p.ObservationReport) {
	if obs == nil {
		obs = &p.ObservationReport{Coverage: map[string]string{}}
	}
	epoch := e.session.Identity.Epoch
	read := func(name string, cursor *uint64, fn drainFunc) {
		events, next, err := fn(ctx, epoch, *cursor)
		if err != nil {
			obs.Coverage[name] = "unavailable"
			return
		}
		*cursor = max(*cursor, next)
		obs.Coverage[name] = "full"
		for _, ev := range events {
			if ev.Epoch != epoch {
				obs.DroppedEvents++
				continue
			}
			e.session.EventCursor++
			ev.Seq = e.session.EventCursor
			ev.Fields = maps.Clone(ev.Fields)
			attribute(&ev, id)
			if name == "app" {
				e.appEvents[ev.Seq] = true
			}
			e.history = append(e.history, ev)
			ev.Fields = maps.Clone(ev.Fields)
			obs.Events = append(obs.Events, ev)
			if len(obs.Events) > maxEvents {
				obs.DroppedEvents++
				obs.Events = obs.Events[1:]
			}
			if len(e.history) > maxEvents {
				delete(e.appEvents, e.history[0].Seq)
				e.history = e.history[1:]
			}
		}
	}
	read("os", &e.osCursor, e.device.DrainOSEvents)
	obs.Coverage["app"] = "unavailable"
	if e.app != nil && e.app.Available(ctx) {
		read("app", &e.appCursor, e.app.DrainAppEvents)
	}
	obs.Cursor = e.session.EventCursor
	obs.Events = slices.Clip(obs.Events)
}
