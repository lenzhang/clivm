package harmony

import (
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
	"time"

	"clivm/internal/protocol"
)

var (
	faultSeparator = regexp.MustCompile(`(?im)^-+\[faultlog\]-+\s*$`)
	// A LastFatalMessage often names the real cause, e.g. "cannot load
	// com.huawei.hms.mapservice.kit/mapLibrary" for a missing shared package.
	fatalModule = regexp.MustCompile(`(?i)cannot load (\S+)/\S+`)
)

// ParseFaultLog extracts native and ArkTS headers without mistaking stack
// frames for process metadata.
func ParseFaultLog(log string) (protocol.ObservedEvent, bool) {
	fields := map[string]string{}
	var kind, ref string
	for _, line := range strings.Split(log, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "/data/log/faultlog/") {
			ref = line
		}
		key, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(key), " ", ""))
		v = strings.TrimSpace(v)
		switch key {
		case "pid", "uid", "timestamp", "reason", "errormessage", "errorname", "signal", "faulttype", "module", "processname", "bundle_name", "bundlename", "exception", "lastfatalmessage":
			if fields[key] == "" {
				fields[key] = v
			}
		}
	}
	lower := strings.ToLower(ref + " " + fields["faulttype"] + " " + fields["reason"])
	switch {
	case fields["errorname"] != "" || fields["errormessage"] != "" || strings.Contains(lower, "jserror") || strings.Contains(lower, "jscrash") || strings.Contains(lower, "arkts"):
		kind = "ArkTS"
	case fields["signal"] != "" || strings.Contains(lower, "cppcrash") || strings.Contains(lower, "sig"):
		kind = "native"
	default:
		return protocol.ObservedEvent{}, false
	}
	fields["kind"] = kind
	reason := fields["reason"]
	if reason == "" {
		reason = strings.TrimSpace(fields["errorname"] + " " + fields["errormessage"] + " " + fields["signal"])
	}
	if msg := fields["lastfatalmessage"]; msg != "" {
		// The fatal message carries the real cause; when it says "cannot load"
		// it also names the missing shared package.
		if m := fatalModule.FindStringSubmatch(msg); m != nil {
			fields["missingmodule"] = m[1]
		}
		reason = strings.TrimSpace(reason + " " + msg)
	}
	return protocol.ObservedEvent{
		Category:    "crash",
		Severity:    "error",
		Summary:     fmt.Sprintf("%s crash: %s", kind, reason),
		Attribution: protocol.AttrBackground,
		Fields:      fields,
		EvidenceRef: ref,
	}, true
}

const (
	maxFaultEvents = 512
	maxSeenFaults  = 2048
)

// OSEventDrainInterval paces guest hidumper calls while the engine polls.
func (*HarmonyAdapter) OSEventDrainInterval() time.Duration { return time.Second }

func (a *HarmonyAdapter) DrainOSEvents(ctx context.Context, epoch, since uint64) ([]protocol.ObservedEvent, uint64, error) {
	b, err := a.run(ctx, "shell", "hidumper", "-e", "--print", a.recipe.AppID)
	if err != nil {
		return nil, since, err
	}
	a.eventsMu.Lock()
	defer a.eventsMu.Unlock()
	if a.seen == nil {
		a.seen = make(map[[32]byte]bool)
	}
	for _, record := range faultSeparator.Split(string(b), -1) {
		hash := sha256.Sum256([]byte(strings.TrimSpace(record)))
		if a.seen[hash] {
			continue
		}
		ev, ok := ParseFaultLog(record)
		if !ok {
			continue
		}
		a.seen[hash] = true
		a.seenOrder = append(a.seenOrder, hash)
		if len(a.seenOrder) > maxSeenFaults {
			delete(a.seen, a.seenOrder[0])
			a.seenOrder = append(a.seenOrder[:0], a.seenOrder[1:]...)
		}
		a.nextSeq++
		ev.Seq = a.nextSeq
		ev.Timestamp = time.Now()
		ev.Epoch = epoch
		if len(a.events) == maxFaultEvents {
			copy(a.events, a.events[1:])
			a.events[len(a.events)-1] = ev
		} else {
			a.events = append(a.events, ev)
		}
	}
	var out []protocol.ObservedEvent
	for _, ev := range a.events {
		if ev.Seq > since && ev.Epoch == epoch {
			out = append(out, ev)
		}
	}
	return out, max(since, a.nextSeq), nil
}
