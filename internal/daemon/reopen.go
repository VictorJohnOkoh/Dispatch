package daemon

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/VictorJohnOkoh/Dispatch/internal/admission"
	"github.com/VictorJohnOkoh/Dispatch/internal/event"
	"github.com/VictorJohnOkoh/Dispatch/internal/harness"
	"github.com/VictorJohnOkoh/Dispatch/internal/protocol"
)

// The caller holds commanding. Release it during launch so Stop can cancel a load.
func (d *Daemon) reopen(w http.ResponseWriter, r *http.Request) bool {
	id := event.SessionID(r.PathValue("session"))
	if s, _, _ := d.sessions.find(id); s != nil {
		return true
	}
	// Serialize starts while restoring history. Commands for a live Session
	// can proceed, and another Run cannot change the history we are reading.
	d.commanding.Unlock()
	d.starting.Lock()
	s, first, err := d.restoreIfClosed(id)
	d.commanding.Lock()
	if err != nil {
		d.starting.Unlock()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return false
	}
	if s == nil {
		d.starting.Unlock()
		return true
	}
	h := d.harness(s.harness)
	vendor := d.vendors.at(s.vendor)
	if h != nil {
		s.caps = h.Adapter.Capabilities()
	}
	dir, containmentErr := d.root.Contain(d.root.String(), s.dir)
	if containmentErr == nil {
		s.dir = dir
	}
	if no := d.admit.Admit(r.Context(), admission.Request{Harness: s.harness, Model: s.model, Vendor: vendor, Dir: s.dir, Live: d.sessions.live()}); no != nil {
		d.starting.Unlock()
		refuse(w, protocol.StatusConflict, protocol.Refusal{Reason: protocol.ReasonAdmission, Detail: no.Reason, Blocking: blockingNames(no.Blocking)})
		return false
	}
	ctx, cancel := context.WithCancel(d.base)
	s.cancel = cancel
	s.sink = &sink{d: d, s: s}
	d.attaching.Lock()
	if _, err := d.write(s, event.KindSessionStarted, first); err != nil {
		d.attaching.Unlock()
		cancel()
		d.starting.Unlock()
		logRefused(w)
		return false
	}
	d.sessions.add(s)
	// A Prompt can arrive without an Event stream, including during a Hub gap.
	if d.readers == 0 {
		if _, err := d.write(s, event.KindHubDetached, &event.NoPayload{}); err != nil {
			d.sessions.remove(s)
			d.attaching.Unlock()
			d.starting.Unlock()
			logRefused(w)
			return false
		}
	}
	d.attaching.Unlock()
	d.starting.Unlock()
	d.commanding.Unlock()
	var run harness.Run
	var detail string
	switch {
	case containmentErr != nil:
		detail = containmentErr.Error()
		d.endFailed(s, event.ErrHarnessFailed, detail)
	case h == nil:
		detail = fmt.Sprintf("this Host serves no Harness named %q", s.harness)
		d.endFailed(s, event.ErrHarnessFailed, detail)
	case vendor == nil:
		detail = "the Session's Vendor is no longer configured"
		d.endFailed(s, event.ErrVendor, detail)
	case s.harness != "passthrough" && s.reference == "":
		detail = "the Harness history reference is missing"
		d.endFailed(s, event.ErrHarnessFailed, detail)
	default:
		run, err = d.launchRun(ctx, s, h, vendor)
		if err != nil {
			detail = err.Error()
		}
	}
	d.commanding.Lock()
	if run == nil {
		refuse(w, protocol.StatusConflict, protocol.Refusal{Reason: protocol.ReasonState, Detail: detail})
		return false
	}
	d.ready(s, run)
	return true
}

// The caller holds starting. A concurrent reopen may already have claimed the slot.
func (d *Daemon) restoreIfClosed(id event.SessionID) (*Session, *event.SessionStarted, error) {
	if s, _, _ := d.sessions.find(id); s != nil {
		return nil, nil, nil
	}
	history, err := d.events.SessionEvents(id)
	if err != nil {
		return nil, nil, err
	}
	// A Session with no Events is unknown, and allow answers that.
	if len(history) == 0 {
		return nil, nil, nil
	}
	var first *event.SessionStarted
	s := &Session{id: id, started: time.Now().UTC()}
	for _, e := range history {
		s.view.Apply(e)
		switch p := e.Payload.(type) {
		case *event.SessionStarted:
			if first == nil {
				first = p
			}
		case *event.SessionReady:
			if p.Reference != "" {
				s.reference = p.Reference
			}
		case *event.PromptSubmitted:
			if first != nil && first.Harness == "passthrough" {
				s.history = append(s.history, harness.Message{Role: "user", Content: p.Text})
			}
		case *event.AssistantMessage:
			if first != nil && first.Harness == "passthrough" {
				s.history = append(s.history, harness.Message{Role: "assistant", Content: p.Text})
			}
		}
	}
	if first == nil {
		return nil, nil, fmt.Errorf("the Session has no SessionStarted")
	}
	s.harness, s.model, s.vendor, s.dir = first.Harness, first.Model, first.Vendor, first.Cwd
	return s, first, nil
}
