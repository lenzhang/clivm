package daemon

import (
	"fmt"
	"slices"
	"strings"

	p "clivm/internal/protocol"
)

// sessionName is what a caller can use instead of a session ID. Projects
// tested at the same time may choose the same names, so the directory that
// started a session is part of it.
type sessionName struct{ workspace, name string }

// reserveName keeps the name of a guest that is still starting.
func (d *Daemon) reserveName(n sessionName) error {
	if n.name == "" {
		return nil
	}
	if err := p.CheckSessionName(n.name); err != nil {
		return invalid(err.Error())
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, s := range d.sessions {
		if s.name == n && s.ctx.Err() == nil {
			return &apiError{409, "name_taken", fmt.Sprintf("session %s is already named %s. Go on with it, end it with clivm down %s, or choose another name", id, n.name, n.name)}
		}
	}
	if d.starting[n] {
		return &apiError{409, "name_taken", fmt.Sprintf("a session named %s is just starting", n.name)}
	}
	if d.starting == nil {
		d.starting = make(map[sessionName]bool)
	}
	d.starting[n] = true
	return nil
}

func (d *Daemon) releaseName(n sessionName) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.starting, n)
}

// find returns the session with an ID, or with a name. A name first means the
// session that workspace started, then the only one that has it anywhere.
func (d *Daemon) find(ref, workspace string) (*session, error) {
	d.mu.Lock()
	if s := d.sessions[ref]; s != nil {
		d.mu.Unlock()
		return s, nil
	}
	var elsewhere []*session
	for _, s := range d.sessions {
		if s.name.name != ref || s.ctx.Err() != nil {
			continue
		}
		if s.name.workspace == workspace {
			d.mu.Unlock()
			return s, nil
		}
		elsewhere = append(elsewhere, s)
	}
	d.mu.Unlock()
	switch len(elsewhere) {
	case 0:
		return nil, d.gone(ref, workspace)
	case 1:
		return elsewhere[0], nil
	}
	var where []string
	for _, s := range elsewhere {
		where = append(where, fmt.Sprintf("%s (started in %s)", s.info.Identity.SessionID, s.name.workspace))
	}
	slices.Sort(where)
	return nil, &apiError{409, "ambiguous_session", fmt.Sprintf("several sessions are named %s: %s. Use the ID", ref, strings.Join(where, ", "))}
}

// ownID drops the session of a request that was addressed by name.
func (s *session) ownID(id *string) {
	if s.name.name != "" && *id == s.name.name {
		*id = ""
	}
}
