package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	p "clivm/internal/protocol"
	"clivm/internal/providers"
	"clivm/internal/snapshot"
)

func snapshotError(err error) error {
	switch {
	case errors.Is(err, snapshot.ErrNotFound):
		return &apiError{404, "snapshot_not_found", err.Error()}
	case errors.Is(err, snapshot.ErrInvalid):
		return invalid(err.Error())
	case errors.Is(err, snapshot.ErrExists):
		return &apiError{409, "snapshot_exists", err.Error()}
	case errors.Is(err, snapshot.ErrInUse):
		return &apiError{409, "snapshot_in_use", err.Error()}
	case errors.Is(err, errors.ErrUnsupported):
		return unsupported("provider cannot save snapshots")
	}
	return err
}

func (d *Daemon) ListSnapshots(target p.TargetOS) ([]p.SnapshotInfo, error) {
	v, err := d.snapshots.List(target)
	return v, snapshotError(err)
}

func (d *Daemon) InspectSnapshot(name string) (p.SnapshotInfo, error) {
	v, err := d.snapshots.Inspect(name)
	return v, snapshotError(err)
}

func (d *Daemon) CloneSnapshot(ctx context.Context, name string, q p.SnapshotCloneRequest) (p.SnapshotInfo, error) {
	v, err := d.snapshots.Clone(ctx, name, q.TargetName, q.Description)
	return v, snapshotError(err)
}

func (d *Daemon) ExportSnapshot(ctx context.Context, name string, q p.SnapshotExportRequest) (p.SnapshotExportResponse, error) {
	v, err := d.snapshots.Export(ctx, name, q.OutputPath, q.Standalone)
	return v, snapshotError(err)
}

func (d *Daemon) ImportSnapshot(ctx context.Context, q p.SnapshotImportRequest) (p.SnapshotInfo, error) {
	v, err := d.snapshots.Import(ctx, q.SourcePath, q.Name)
	return v, snapshotError(err)
}

func (d *Daemon) DeleteSnapshot(name string) error {
	if err := snapshot.ValidateName(name); err != nil {
		return snapshotError(err)
	}
	d.snapshotMu.Lock()
	defer d.snapshotMu.Unlock()
	d.mu.Lock()
	var users []string
	for id, s := range d.sessions {
		// Snapshot is immutable from publication through destruction.
		if s.info.Snapshot == name {
			users = append(users, id)
		}
	}
	d.mu.Unlock()
	if len(users) > 0 {
		slices.Sort(users)
		return snapshotError(fmt.Errorf("%w: %s started from %s. End it with clivm down SESSION first", snapshot.ErrInUse, strings.Join(users, ", "), name))
	}
	return snapshotError(d.snapshots.Delete(name))
}

func snapshotPost[T, R any](mux *http.ServeMux, path string, fn func(context.Context, string, T) (R, error)) {
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		var q T
		if err := decode(w, r, &q); err != nil {
			respond(w, nil, err)
			return
		}
		v, err := fn(r.Context(), r.PathValue("name"), q)
		respond(w, v, err)
	})
}

func (d *Daemon) snapshotRoutes(mux *http.ServeMux) {
	route(mux, d, "POST", p.SubSnapshot, func(s *session, ctx context.Context, q p.SnapshotSaveRequest, _ *http.Request) (any, error) {
		saver, ok := s.provider.(providers.SnapshotProvider)
		if !ok {
			return nil, unsupported("provider cannot save snapshots")
		}
		info := p.SnapshotInfo{Arch: s.arch, Name: q.Name, Description: q.Description, Target: s.info.Target, Provider: s.info.Provider, AppID: s.info.AppID, AppBuildID: s.info.AppBuildID}
		v, err := d.snapshots.Create(ctx, info, templateDir(s.provider), func(dir string) (providers.SnapshotArtifact, error) {
			return saver.SaveSnapshot(ctx, s.info.Identity.InstanceID, dir, providers.SnapshotSaveOptions{Name: q.Name, Description: q.Description, DiskOnly: q.DiskOnly})
		})
		return v, snapshotError(err)
	})
	const byName = p.RouteSnapshotByName + "{name}"
	mux.HandleFunc("GET "+p.RouteSnapshots, func(w http.ResponseWriter, r *http.Request) {
		v, err := d.ListSnapshots(p.TargetOS(r.URL.Query().Get("target")))
		respond(w, v, err)
	})
	mux.HandleFunc("GET "+byName, func(w http.ResponseWriter, r *http.Request) {
		v, err := d.InspectSnapshot(r.PathValue("name"))
		respond(w, v, err)
	})
	mux.HandleFunc("DELETE "+byName, func(w http.ResponseWriter, r *http.Request) {
		respond(w, nil, d.DeleteSnapshot(r.PathValue("name")))
	})
	snapshotPost(mux, byName+"/clone", d.CloneSnapshot)
	snapshotPost(mux, byName+"/export", d.ExportSnapshot)
	snapshotPost(mux, p.RouteSnapshotImport, func(ctx context.Context, _ string, q p.SnapshotImportRequest) (p.SnapshotInfo, error) {
		return d.ImportSnapshot(ctx, q)
	})
}
