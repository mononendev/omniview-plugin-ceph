package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// redactor replaces identifying values consistently across all files:
// the fsid, other UUIDs (OSD uuids), IP addresses, host names and device
// serials; kernel versions become one generic value. Configuration values
// other than numbers and booleans, crash backtraces and host details are
// dropped.
type redactor struct {
	fakeFSID string
	realFSID string
	hosts    map[string]string // real host name to host-N
	devices  map[string]string // device id to device-N
	ips      map[string]string
	uuids    map[string]string // other UUIDs to 0a1b2c3d-0000-4000-8000-N
	hostRe   *regexp.Regexp
}

func newRedactor(fakeFSID string) *redactor {
	return &redactor{fakeFSID: fakeFSID, hosts: map[string]string{}, devices: map[string]string{}, ips: map[string]string{}, uuids: map[string]string{}}
}

func (r *redactor) notes() []string {
	return []string{"fsid replaced", "other UUIDs mapped to 0a1b2c3d-0000-4000-8000-N", "kernel versions replaced by " + genericKernel, "IP addresses mapped to 198.18.0.0/15 and 2001:db8::/32", "host names mapped to host-N",
		"device ids mapped to device-N", "config values other than numbers and booleans replaced", "crash details reduced to id, time, entity, archived"}
}

func decodeAny(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func (r *redactor) addHost(h string) {
	h = strings.TrimSpace(h)
	if h == "" || len(h) < 2 {
		return
	}
	for _, name := range []string{h, strings.SplitN(h, ".", 2)[0]} {
		if _, ok := r.hosts[name]; !ok && len(name) >= 2 {
			r.hosts[name] = fmt.Sprintf("host-%d", len(r.hosts)+1)
		}
	}
}

func (r *redactor) addDevice(id string) {
	if id == "" {
		return
	}
	if _, ok := r.devices[id]; !ok {
		r.devices[id] = fmt.Sprintf("device-%d", len(r.devices)+1)
	}
}

// learn collects identifiers from one command's output.
func (r *redactor) learn(name cephcmd.Name, b []byte) error {
	v, err := decodeAny(b)
	if err != nil {
		return err
	}
	switch name {
	case cephcmd.CmdStatus, cephcmd.CmdOSDDump, cephcmd.CmdMonDump:
		if m, ok := v.(map[string]any); ok {
			if f, ok := m["fsid"].(string); ok {
				r.realFSID = f
			}
		}
	}
	switch name {
	case cephcmd.CmdOSDMetadata:
		for _, e := range asList(v) {
			m, _ := e.(map[string]any)
			if h, ok := m["hostname"].(string); ok {
				r.addHost(h)
			}
			if ids, ok := m["device_ids"].(string); ok {
				for _, pair := range strings.Split(ids, ",") {
					if _, id, ok := strings.Cut(pair, "="); ok {
						r.addDevice(id)
					}
				}
			}
		}
	case cephcmd.CmdOSDCrushDump:
		if m, ok := v.(map[string]any); ok {
			for _, b := range asList(m["buckets"]) {
				bm, _ := b.(map[string]any)
				if bm["type_name"] == "host" {
					if n, ok := bm["name"].(string); ok {
						base, _, _ := strings.Cut(n, "~")
						r.addHost(base)
					}
				}
			}
		}
	case cephcmd.CmdMonDump:
		if m, ok := v.(map[string]any); ok {
			for _, mon := range asList(m["mons"]) {
				mm, _ := mon.(map[string]any)
				if n, ok := mm["name"].(string); ok {
					r.addHost(n)
				}
			}
		}
	case cephcmd.CmdMgrDump:
		if m, ok := v.(map[string]any); ok {
			if n, ok := m["active_name"].(string); ok {
				r.addHost(n)
			}
			for _, s := range asList(m["standbys"]) {
				sm, _ := s.(map[string]any)
				if n, ok := sm["name"].(string); ok {
					r.addHost(n)
				}
			}
		}
	case cephcmd.CmdDeviceLs:
		for _, e := range asList(v) {
			m, _ := e.(map[string]any)
			if id, ok := m["devid"].(string); ok {
				r.addDevice(id)
			}
			for _, l := range asList(m["location"]) {
				lm, _ := l.(map[string]any)
				if h, ok := lm["host"].(string); ok {
					r.addHost(h)
				}
			}
		}
	}
	r.compile()
	return nil
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func (r *redactor) compile() {
	var names []string
	for n := range r.hosts {
		names = append(names, regexp.QuoteMeta(n))
	}
	for n := range r.devices {
		names = append(names, regexp.QuoteMeta(n))
	}
	if len(names) == 0 {
		r.hostRe = nil
		return
	}
	// Longest first, so that "pve1.example" wins over "pve1".
	slices.SortFunc(names, func(a, b string) int { return len(b) - len(a) })
	r.hostRe = regexp.MustCompile(`(^|[^A-Za-z0-9_-])(` + strings.Join(names, "|") + `)($|[^A-Za-z0-9_-])`)
}

var (
	reIPv4 = regexp.MustCompile(`\b(\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3})\b`)
	reIPv6 = regexp.MustCompile(`\[?([0-9a-fA-F]{0,4}(:[0-9a-fA-F]{0,4}){2,7})\]?`)
	// version lines must keep the word "ceph" even if a host is called so
	reVersion = regexp.MustCompile(`^ceph version `)
	reNumBool = regexp.MustCompile(`^(true|false|-?\d+(\.\d+)?([eE][-+]?\d+)?)$`)
	reUUID    = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
)

// genericKernel replaces every kernel version: it names the distribution and build of the hosts.
const genericKernel = "6.1.0-generic"

// uuid maps a UUID other than the fake fsid consistently.
func (r *redactor) uuid(s string) string {
	if strings.EqualFold(s, r.fakeFSID) {
		return s
	}
	key := strings.ToLower(s)
	if out, ok := r.uuids[key]; ok {
		return out
	}
	out := fmt.Sprintf("0a1b2c3d-0000-4000-8000-%012x", len(r.uuids))
	r.uuids[key] = out
	return out
}

func (r *redactor) ip(s string) string {
	if out, ok := r.ips[s]; ok {
		return out
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return s
	}
	n := len(r.ips) + 1
	var out string
	if a.Is4() {
		out = fmt.Sprintf("198.18.%d.%d", (n>>8)&0xff, n&0xff)
	} else {
		out = fmt.Sprintf("2001:db8::%x", n)
	}
	r.ips[s] = out
	return out
}

func (r *redactor) str(s string) string {
	if r.realFSID != "" {
		s = strings.ReplaceAll(s, r.realFSID, r.fakeFSID)
	}
	s = reUUID.ReplaceAllStringFunc(s, r.uuid)
	s = reIPv4.ReplaceAllStringFunc(s, func(m string) string { return r.ip(m) })
	s = reIPv6.ReplaceAllStringFunc(s, func(m string) string {
		inner := strings.Trim(m, "[]")
		if _, err := netip.ParseAddr(inner); err != nil {
			return m
		}
		return strings.Replace(m, inner, r.ip(inner), 1)
	})
	if r.hostRe != nil && !reVersion.MatchString(s) {
		s = r.hostRe.ReplaceAllStringFunc(s, func(m string) string {
			sub := r.hostRe.FindStringSubmatch(m)
			name := sub[2]
			rep, ok := r.hosts[name]
			if !ok {
				rep = r.devices[name]
			}
			return sub[1] + rep + sub[3]
		})
	}
	return s
}

func (r *redactor) walk(v any) any {
	switch x := v.(type) {
	case string:
		return r.str(x)
	case []any:
		for i := range x {
			x[i] = r.walk(x[i])
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			if _, isText := e.(string); isText && k == "kernel_version" {
				out[k] = genericKernel
				continue
			}
			out[r.str(k)] = r.walk(e)
		}
		return out
	}
	return v
}

var dropMetadata = []string{"kernel_description", "cpu", "hostname_fqdn", "container_hostname"}

// apply returns the redacted output of one command.
func (r *redactor) apply(name cephcmd.Name, b []byte) ([]byte, error) {
	v, err := decodeAny(b)
	if err != nil {
		return nil, err
	}
	switch name {
	case cephcmd.CmdConfigDump:
		for _, e := range asList(v) {
			m, _ := e.(map[string]any)
			n, _ := m["name"].(string)
			val, _ := m["value"].(string)
			if cephcmd.IsSecretOption(n) || !reNumBool.MatchString(val) {
				m["value"] = "<redacted>"
			}
		}
	case cephcmd.CmdLogLast:
		// Only the health lines, with their time: the other lines name daemons, hosts and addresses.
		kept := []any{}
		for _, e := range asList(v) {
			m, _ := e.(map[string]any)
			msg, _ := m["message"].(string)
			if strings.HasPrefix(msg, "Health check ") {
				kept = append(kept, map[string]any{"stamp": m["stamp"], "channel": m["channel"], "priority": m["priority"], "message": msg})
			}
		}
		v = kept
	case cephcmd.CmdCrashLs:
		for i, e := range asList(v) {
			m, _ := e.(map[string]any)
			keep := map[string]any{}
			for _, k := range []string{"crash_id", "timestamp", "entity_name", "archived", "ceph_version"} {
				if val, ok := m[k]; ok {
					keep[k] = val
				}
			}
			v.([]any)[i] = keep
		}
	case cephcmd.CmdOSDMetadata:
		for _, e := range asList(v) {
			m, _ := e.(map[string]any)
			for _, k := range dropMetadata {
				delete(m, k)
			}
		}
	}
	v = r.walk(v)
	return json.Marshal(v)
}
