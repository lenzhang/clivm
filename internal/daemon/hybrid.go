package daemon

import (
	"cmp"
	"context"
	"os"
	"strings"
	"time"

	"clivm/internal/adapters"
	"clivm/internal/hybrid"
	p "clivm/internal/protocol"
)

type hybridDevice struct {
	adapters.DeviceAdapter
	cdp, flutter string
}

func withHybrid(device adapters.DeviceAdapter, recipe p.EnvironmentRecipe) adapters.DeviceAdapter {
	cdp := cmp.Or(recipe.CDPURL, os.Getenv("CLIVM_CDP_URL"))
	flutter := cmp.Or(recipe.FlutterURL, os.Getenv("CLIVM_FLUTTER_URL"))
	if cdp == "" && flutter == "" {
		return device
	}
	return &hybridDevice{device, cdp, flutter}
}

// OpenLive passes on the wrapped device's live screen.
func (d *hybridDevice) OpenLive(ctx context.Context) (adapters.LiveSession, error) {
	return adapters.OpenLive(ctx, d.DeviceAdapter)
}

// Number against the full native tree before applying filters. The engine
// takes an unfiltered snapshot to validate a previously returned handle.
func (d *hybridDevice) InspectUI(ctx context.Context, epoch uint64, q p.UIQuery) (*p.UISnapshot, error) {
	ui, err := d.DeviceAdapter.InspectUI(ctx, epoch, p.UIQuery{Scope: q.Scope})
	if err != nil || ui == nil {
		return ui, err
	}
	var sources []hybrid.HybridSource
	if d.cdp != "" {
		probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		src, err := hybrid.InspectCDP(probe, d.cdp)
		cancel()
		if err == nil {
			sources = append(sources, src)
		}
	}
	if d.flutter != "" {
		probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		src, err := hybrid.InspectFlutter(probe, d.flutter, p.UINode{}, 0)
		cancel()
		if err == nil {
			sources = append(sources, src)
		}
	}
	merged, err := hybrid.GraftHybridNodes(ui, sources...)
	if err != nil {
		return ui, nil
	}
	if q == (p.UIQuery{Scope: q.Scope}) {
		return merged, nil
	}
	merged.ReturnedNodes = 0
	find := strings.ToLower(q.FindText)
	var filter func([]p.UINode, bool) []p.UINode
	filter = func(nodes []p.UINode, within bool) []p.UINode {
		var out []p.UINode
		for _, n := range nodes {
			inside := within || n.Ref == q.WithinRef || n.ParentItem == q.WithinRef
			keep := inside && (!q.Interactive || n.Interactive) && (q.SinceRev == 0 || n.SubtreeRevision > q.SinceRev) && strings.Contains(strings.ToLower(n.Name+" "+n.Value), find)
			if keep {
				if q.TokenBudget > 0 && (merged.ReturnedNodes+1)*32 > q.TokenBudget {
					merged.Truncated = true
					break
				}
				merged.ReturnedNodes++
			}
			n.Children = filter(n.Children, inside)
			if keep {
				out = append(out, n)
			} else {
				out = append(out, n.Children...)
			}
		}
		return out
	}
	merged.Nodes = filter(merged.Nodes, q.WithinRef == "")
	return merged, nil
}
