package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"os"
	"strings"

	"clivm/apps/verify-lab/guest-ui"
)

func guestProfile(env, cmdline string) string {
	if env != "" {
		return env
	}
	for _, s := range strings.Fields(cmdline) {
		if value, ok := strings.CutPrefix(s, "clivm.profile="); ok {
			return value
		}
	}
	return "desktop"
}

func (a *app) window() (string, image.Point) {
	if a.lab == nil {
		return "CLIVM Demo", image.Pt(800, 480)
	}
	return a.lab.Title(), a.lab.Size()
}

func (a *app) reset() error {
	if a.lab == nil {
		return a.save(state{})
	}
	profile := "desktop"
	if a.lab.Mobile {
		profile = "mobile"
	}
	l, err := guestui.New(profile, guestui.State{})
	if err != nil {
		return err
	}
	if err = a.persist(l.State); err != nil {
		return err
	}
	*a.lab = l
	return nil
}

func (a *app) labInput(r action) error {
	l := *a.lab
	var err error
	switch r.Kind {
	case "reset_app":
		return a.reset()
	case "tap", "pointer_up", "pointer_move", "pointer_down":
		if r.From != nil {
			err = l.Pointer(r.Kind, image.Pt(r.From.X, r.From.Y))
		} else {
			err = l.Tap(a.target(r))
		}
	case "type", "text":
		if (r.From != nil || r.Target != (selector{})) && a.target(r) != "input_task" {
			return errors.New("expected input_task")
		}
		err = l.Type(r.Text)
	case "back":
		err = l.Key("Back")
	case "key":
		err = l.Key(r.Key)
	case "swipe", "scroll":
		if r.From == nil || r.To == nil {
			return errors.New("missing gesture coordinates")
		}
		err = l.Swipe(image.Pt(r.From.X, r.From.Y), image.Pt(r.To.X, r.To.Y))
	case "wheel":
		err = l.Swipe(image.Pt(r.X, r.Y), image.Pt(r.X, r.Y-r.DeltaY))
	default:
		return errors.New("unknown action")
	}
	if err != nil {
		return err
	}
	old := a.lab.State
	if old.Counter != l.Counter || old.Dark != l.Dark || old.Sync != l.Sync || old.Selected != l.Selected || len(old.Tasks) != len(l.Tasks) {
		if err = a.persist(l.State); err != nil {
			return err
		}
	}
	*a.lab = l
	return nil
}

// The embedded app has a JSON record, not a SQLite runtime. Support only the
// read-only projections below and always reopen the committed record.
func (a *app) query(sql string) ([]object, error) {
	if a.lab == nil {
		return nil, unsupported
	}
	data, err := os.ReadFile(a.path)
	if err != nil {
		return nil, err
	}
	var s guestui.State
	if err = json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	q := strings.Join(strings.Fields(strings.ToLower(strings.TrimSuffix(strings.TrimSpace(sql), ";"))), " ")
	q = strings.ReplaceAll(q, ", ", ",")
	switch q {
	case "select * from state":
		return []object{{"counter": s.Counter, "dark": s.Dark, "sync": s.Sync, "selected": s.Selected, "tasks": len(s.Tasks)}}, nil
	case "select count(*) from tasks":
		return []object{{"count(*)": len(s.Tasks)}}, nil
	}
	columns, order, ok := strings.Cut(q, " from tasks")
	if !ok || (order != "" && order != " order by id" && order != " order by id asc" && order != " order by id desc") {
		return nil, errors.New("expected SELECT from tasks or state")
	}
	switch columns {
	case "select *", "select id,title", "select title", "select id", "select text", "select id,text":
	default:
		return nil, fmt.Errorf("unsupported projection %q", columns)
	}
	rows := make([]object, 0, len(s.Tasks))
	for i := range s.Tasks {
		if order == " order by id desc" {
			i = len(s.Tasks) - 1 - i
		}
		row := object{}
		if columns == "select *" || strings.Contains(columns, "id") {
			row["id"] = i + 1
		}
		if columns == "select *" || strings.Contains(columns, "title") {
			row["title"] = s.Tasks[i]
		}
		if strings.Contains(columns, "text") {
			row["text"] = s.Tasks[i]
		}
		rows = append(rows, row)
	}
	return rows, nil
}
