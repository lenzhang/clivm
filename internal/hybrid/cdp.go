package hybrid

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"clivm/internal/protocol"
)

var debugClient = &http.Client{
	Timeout:       10 * time.Second,
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func getJSON(ctx context.Context, raw string, dst any) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return errors.New("expected http debug endpoint")
	}
	addr, err := loopbackAddress(u)
	if err != nil {
		return err
	}
	u.Host = addr
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return err
	}
	resp, err := debugClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("debug endpoint: %s", resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxMessage)).Decode(dst)
}

type Target struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

func DiscoverTargets(ctx context.Context, port int) ([]Target, error) {
	base := fmt.Sprintf("http://127.0.0.1:%d/json", port)
	return discover(ctx, base)
}

// InspectCDP accepts a loopback discovery origin, list URL or page socket.
func InspectCDP(ctx context.Context, endpoint string) (HybridSource, error) {
	if strings.HasPrefix(endpoint, "ws://") {
		return InspectWebView(ctx, Target{WebSocketDebuggerURL: endpoint}, protocol.UINode{}, 0)
	}
	base := strings.TrimRight(endpoint, "/")
	if !strings.HasSuffix(base, "/json") && !strings.HasSuffix(base, "/json/list") {
		base += "/json"
	}
	targets, err := discover(ctx, base)
	if err != nil {
		return HybridSource{}, err
	}
	for _, t := range targets {
		if t.WebSocketDebuggerURL != "" && (t.Type == "page" || t.Type == "webview" || t.Type == "") {
			return InspectWebView(ctx, t, protocol.UINode{}, 0)
		}
	}
	return HybridSource{}, errors.New("no WebView debug target")
}

func discover(ctx context.Context, base string) ([]Target, error) {
	var targets []Target
	if err := getJSON(ctx, base, &targets); err != nil {
		if err = getJSON(ctx, base+"/list", &targets); err != nil {
			return nil, err
		}
	}
	return targets, nil
}

const domQuery = `(() => {
 const elements = [];
 for (const e of document.querySelectorAll('button,a,input,textarea,select,[role],[data-testid],h1,h2,h3,h4,h5,h6,label,p,summary,[contenteditable=true],[tabindex]')) {
  const r=e.getBoundingClientRect(), s=getComputedStyle(e);
  if (r.width<=0 || r.height<=0 || r.bottom<=0 || r.right<=0 || r.left>=innerWidth ||
      r.top>=innerHeight || s.visibility!=='visible' || s.opacity==='0' || e.closest('[hidden],[aria-hidden=true]')) continue;
  elements.push({tagName:e.tagName, role:e.getAttribute('role'), id:e.id, testID:e.getAttribute('data-testid'),
    name:e.getAttribute('aria-label') || e.innerText?.trim() || e.placeholder || e.title,
    value:e.type==='password' ? '' : String(e.value ?? ''), focused:e===document.activeElement,
    disabled:e.matches(':disabled') || e.getAttribute('aria-disabled')==='true',
    interactive:e.tabIndex>=0 || e.isContentEditable, x:r.x,y:r.y,width:r.width,height:r.height});
 }
 return {dpr:window.devicePixelRatio, elements};
})()`

type domPage struct {
	DPR      float64
	Elements []struct {
		TagName, Role, Name, Value, ID, TestID string
		Disabled, Focused, Interactive         bool
		X, Y, Width, Height                    float64
	}
}

// InspectWebView evaluates a single read-only query on a discovered target.
// A zero scale uses the page DPR. A positive scale overrides it for hosts
// whose device coordinates already use logical points.
func InspectWebView(ctx context.Context, target Target, host protocol.UINode, scale float64) (HybridSource, error) {
	src := source(WebView, host)
	var page domPage
	err := withSocket(ctx, target.WebSocketDebuggerURL, func(rw *bufio.ReadWriter) error {
		req, err := json.Marshal(map[string]any{"id": 1, "method": "Runtime.evaluate", "params": map[string]any{"expression": domQuery, "returnByValue": true}})
		if err != nil {
			return err
		}
		if err = writeFrame(rw.Writer, 1, req); err != nil {
			return err
		}
		for {
			data, err := readMessage(rw)
			if err != nil {
				return err
			}
			var reply struct {
				ID     int
				Error  *struct{ Message string }
				Result struct {
					ExceptionDetails json.RawMessage
					Result           struct{ Value *domPage }
				}
			}
			if err = json.Unmarshal(data, &reply); err != nil {
				return err
			}
			if reply.ID != 1 {
				continue
			}
			if reply.Error != nil {
				return fmt.Errorf("CDP: %s", reply.Error.Message)
			}
			if reply.Result.ExceptionDetails != nil || reply.Result.Result.Value == nil {
				return errors.New("DOM evaluation failed")
			}
			page = *reply.Result.Result.Value
			return nil
		}
	})
	if err != nil {
		return src, err
	}
	if scale <= 0 {
		scale = page.DPR
	}
	if scale <= 0 {
		scale = 1
	}
	for _, e := range page.Elements {
		if e.Width <= 0 || e.Height <= 0 {
			continue
		}
		role := strings.ToLower(e.Role)
		tag := strings.ToLower(e.TagName)
		if role == "" {
			role = tag
			switch tag {
			case "a":
				role = "link"
			case "input", "textarea":
				role = "textbox"
			case "select":
				role = "combobox"
			case "h1", "h2", "h3", "h4", "h5", "h6":
				role = "heading"
			}
		}
		switch role {
		case "button", "link", "textbox", "combobox", "checkbox", "radio", "switch", "slider", "tab", "menuitem", "option", "summary", "searchbox":
			e.Interactive = true
		}
		if e.TestID == "" {
			e.TestID = e.ID
		}
		src.Nodes = append(src.Nodes, protocol.UINode{
			WindowID: host.WindowID, ParentItem: host.Ref, Role: role, Name: e.Name, Value: e.Value, TestID: e.TestID,
			Bounds:  screenRect(host.Bounds, scale, e.X, e.Y, e.Width, e.Height),
			Enabled: !e.Disabled, Focused: e.Focused, Interactive: e.Interactive,
		})
	}
	return src, nil
}
