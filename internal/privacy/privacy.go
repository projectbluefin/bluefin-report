// Package privacy turns a snapshot into the exact bytes a user reviews and may publish.
//
// Order: drop identifying families by name, redact patterns in what remains,
// then enforce a size budget by omitting whole families. The output is always valid JSON.
package privacy

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/projectbluefin/bluefin-report/internal/snapshot"
)

// MaxBytes is the default attachment budget: 1 MiB minus room for the ```json fence
// publish wraps it in, so the GitHub artifact body stays under 1 MiB.
const MaxBytes = 1<<20 - 4<<10

// Options are the user's choices in Review.
type Options struct {
	Username    string            // login name to scrub wherever it appears
	IncludeUser bool              // attach the user-scope report
	KeepFiles   []string          // io.systemd.Files.* families the user explicitly opted in
	MaxBytes    int               // 0 means MaxBytes
	Extras      map[string]string // opt-in sections (extras.Sections keys); redacted like metrics
}

// Payload is what Review shows and Publish sends, byte for byte.
type Payload struct {
	JSON    []byte
	Removed map[string]int    // rule → number of values removed or rewritten
	Omitted []string          // families dropped to fit the budget
	Extras  map[string]string // Options.Extras after redaction, for the issue body
	// Summary is the snapshot summary with its unit names and warnings redacted, for the
	// issue body. Unit names carry identities too (var-home-<user>-….mount, sshd@…-<ip>:<port>.service).
	Summary snapshot.Summary
}

type document struct {
	MediaType string `json:"mediaType"`
	// Extras comes first so the size-limited Review preview always shows the opt-in diagnostics.
	Extras map[string]string `json:"extras,omitempty"`
	// User precedes System for the same reason: the opt-in user scope is small, while
	// the system report alone overflows the preview and would hide it (#85).
	User            *snapshot.Report `json:"user,omitempty"`
	System          snapshot.Report  `json:"system"`
	OmittedFamilies []string         `json:"omittedFamilies,omitempty"`
}

// dropped families identify the machine and have no diagnostic value for a public report.
var droppedExact = []string{
	"io.systemd.Basic.Hostname",
	"io.systemd.Basic.MachineID",
	"io.systemd.Basic.BootID",
	// SMBIOS values unique to one physical machine; the make/model/firmware fields stay.
	"io.systemd.Basic.SMBIOS.SystemSerialNumber",
	"io.systemd.Basic.SMBIOS.SystemUUID",
	"io.systemd.Basic.SMBIOS.BaseBoardSerial",
	"io.systemd.Basic.SMBIOS.ChassisSerialNumber",
	"io.systemd.Basic.SMBIOS.BaseBoardAssetTag",
	"io.systemd.Basic.SMBIOS.ChassisAssetTagNumber",
}

var droppedPrefix = []string{
	"io.systemd.Basic.MachineInfo.",
	"io.systemd.Files.",  // privileged reads of arbitrary files; opt-in per family
	"io.systemd.Report.", // report signers publish per-machine keys, which link every report to one machine
}

var (
	// Besides the colon form: systemd predictable USB/MAC interface names
	// (enx02005e102030, wlx..., wwx...) and BlueZ object paths (dev_02_00_5E_10_20_30).
	// PipeWire audio names use the same underscore form after bluez_card. or bluez_output.
	// A systemd escape also starts a match; see reEscape.
	reMAC = regexp.MustCompile(`(?:\\x[0-9a-f]{2}|\b)(?i:[0-9a-f]{2}(?::[0-9a-f]{2}){5}|(?:en|wl|ww)x[0-9a-f]{12}|dev(?:_[0-9a-f]{2}){6}|bluez_[a-z_]+\.[0-9a-f]{2}(?:_[0-9a-f]{2}){5})\b`)
	// udev by-id links embed disk and serial device serial numbers and WWNs in both
	// paths (/dev/disk/by-id/..., /dev/serial/by-id/...) and systemd device unit
	// names (dev-disk-by\x2did-....device).
	reByID  = regexp.MustCompile(`\b(?:by-id/|by\\{1,2}x2did-)[^\s"'` + "`" + `()\[\]{}<>,;/]+`)
	reIPish = regexp.MustCompile(`[0-9A-Fa-f.:]*[.:][0-9A-Fa-f.:]*`)
	reEmail = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	reHome  = regexp.MustCompile(`(?:/var)?/home/[^/\s"]+`)
	// Greedy to the last quote on the line: a network name may itself contain an apostrophe
	// ('Dana's Flat'), and NetworkManager does not escape it.
	reQuoted = regexp.MustCompile(`'[^\n]*'`)
	reUnit   = regexp.MustCompile(`\.(service|socket|target|mount|automount|swap|timer|path|slice|scope|device)$`)
	// systemd escapes characters in unit names as \xNN ("-" is \x2d). The digits are word
	// characters, so an identity written right after one has no word boundary before it.
	reEscape = regexp.MustCompile(`^\\x[0-9a-f]{2}`)
	// CSI commands and charset selection (such as "\x1b(B" in a color reset)
	// can hide a word boundary or split a name.
	reTerminalEscape = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|[ -/]+[0-~])`)
)

var hostname = os.Hostname

// localIDs pair the machine and boot ID families with the local files holding the same
// values. The files are read even when the system report is missing or rejected, so
// copies in user metrics (a journal entry's _MACHINE_ID, _BOOT_ID, __CURSOR) are still caught.
var localIDs = []struct{ name, rule, path string }{
	{"io.systemd.Basic.MachineID", "machine ID", "/etc/machine-id"},
	{"io.systemd.Basic.BootID", "boot ID", "/proc/sys/kernel/random/boot_id"},
}

// idShape accepts the 32-hex journal form and the kernel's dashed UUID form; anything
// else (e.g. the "uninitialized" first-boot marker in /etc/machine-id) is not an ID.
var idShape = regexp.MustCompile(`^[0-9a-f]{32}$|^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// Build produces the reviewed payload from a snapshot. It refuses to return a
// payload unless a hostname identity can be resolved locally or from a report.
func Build(s snapshot.Snapshot, opt Options) (Payload, error) {
	if opt.MaxBytes == 0 {
		opt.MaxBytes = MaxBytes
	}
	r := redactor{removed: map[string]int{}}
	// The system report may be missing or rejected; os.Hostname still catches the
	// hostname in user metrics and extras.
	hosts := []string{}
	if h, err := hostname(); err == nil {
		hosts = append(hosts, h)
	}
	for _, report := range []snapshot.Report{s.System, s.User} {
		for _, m := range report.Metrics {
			if m.Name == "io.systemd.Basic.Hostname" {
				var reported string
				if json.Unmarshal(m.Value, &reported) == nil {
					hosts = append(hosts, reported)
				}
			}
		}
	}
	// A full name ("orca.example.com") also appears in logs as its first label alone.
	for _, h := range slices.Clone(hosts) {
		if short, _, ok := strings.Cut(h, "."); ok {
			hosts = append(hosts, short)
		}
	}
	// Longest first, so "orca" never leaves the "-desk" of "orca-desk" behind.
	slices.SortFunc(hosts, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	for _, h := range slices.Compact(hosts) {
		r.literal("hostname", h)
	}
	if len(r.literals) == 0 {
		return Payload{}, fmt.Errorf("cannot prepare a private report: hostname identity unavailable")
	}
	// Dropping the MachineID and BootID families by name is not enough: their values
	// recur inside other metrics, such as the journal entry carried by
	// io.systemd.Journal.HighPriorityMessage (_MACHINE_ID, _BOOT_ID, __CURSOR).
	for _, id := range localIDs {
		values := []string{}
		if b, err := os.ReadFile(id.path); err == nil {
			values = append(values, string(b))
		}
		for _, report := range []snapshot.Report{s.System, s.User} {
			for _, m := range report.Metrics {
				var reported string
				if m.Name == id.name && json.Unmarshal(m.Value, &reported) == nil {
					values = append(values, reported)
				}
			}
		}
		seen := []string{}
		for _, v := range values {
			// The kernel prints the boot ID as a dashed UUID; the journal writes 32 hex digits.
			v = strings.TrimSpace(v)
			if !idShape.MatchString(v) {
				continue
			}
			for _, form := range []string{v, strings.ReplaceAll(v, "-", "")} {
				if !slices.Contains(seen, form) {
					seen = append(seen, form)
					r.literal(id.rule, form)
				}
			}
		}
	}
	r.literal("username", opt.Username)

	doc := document{MediaType: s.System.MediaType, System: r.report(s.System, opt.KeepFiles)}
	if opt.IncludeUser {
		u := r.report(s.User, opt.KeepFiles)
		doc.User = &u
	}
	if len(opt.Extras) > 0 {
		doc.Extras = map[string]string{}
		for k, v := range opt.Extras {
			switch k {
			case "networkLog": // NetworkManager quotes connection names and SSIDs
				doc.Extras[k] = r.text(r.replace(reQuoted, v, "connection name", "'[name]'"))
			case "gnomeExtensions": // UUIDs like dash-to-dock@micxgx.gmail.com name public extensions
				doc.Extras[k] = r.scrub(v, false)
			default:
				doc.Extras[k] = r.text(v)
			}
		}
	}
	// The issue body lists failed units from both scopes whether or not the user report is attached.
	scrubbed := s
	scrubbed.Warnings = r.texts(s.Warnings)
	sum := scrubbed.Summary() // derives Unreachable from the scrubbed warnings
	sum.FailedUnits = r.texts(sum.FailedUnits)

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return Payload{}, err
	}
	for len(out) > opt.MaxBytes {
		fam := largestFamily(doc)
		if fam == "" {
			return Payload{}, fmt.Errorf("report is %d bytes with no metrics left to omit", len(out))
		}
		doc.System.Metrics = without(doc.System.Metrics, fam)
		if doc.User != nil {
			doc.User.Metrics = without(doc.User.Metrics, fam)
		}
		doc.OmittedFamilies = append(doc.OmittedFamilies, fam)
		if out, err = json.MarshalIndent(doc, "", "  "); err != nil {
			return Payload{}, err
		}
	}
	return Payload{JSON: out, Removed: r.removed, Omitted: doc.OmittedFamilies, Extras: doc.Extras, Summary: sum}, nil
}

type redactor struct {
	literals []*regexp.Regexp
	names    []string
	removed  map[string]int
}

// literal scrubs an exact word (hostname, username), including the form systemd uses
// in unit names, where "-" is escaped as `\x2d`. Word boundaries keep short known
// identities from replacing fragments of diagnostic words; an escape also starts a word.
func (r *redactor) literal(rule, v string) {
	if strings.TrimSpace(v) == "" {
		return
	}
	for _, form := range slices.Compact([]string{v, strings.ReplaceAll(v, "-", `\x2d`)}) {
		r.literals = append(r.literals, regexp.MustCompile(`(?:\\x[0-9a-f]{2}|\b)`+regexp.QuoteMeta(form)+`\b`))
		r.names = append(r.names, rule)
	}
}

func (r *redactor) report(in snapshot.Report, keep []string) snapshot.Report {
	out := snapshot.Report{MediaType: in.MediaType, Timestamp: in.Timestamp}
	for _, m := range in.Metrics {
		if dropped(m.Name) && !slices.Contains(keep, m.Name) {
			r.removed["identifying metric"]++
			continue
		}
		net := strings.HasPrefix(m.Name, "io.systemd.Network.")
		m.Object = r.text(r.virtualIf(net, m.Object))
		if fields, changed := r.value(m.Fields, net); changed {
			m.Fields = fields.(map[string]any)
		}
		var value any
		decoder := json.NewDecoder(bytes.NewReader(m.Value))
		decoder.UseNumber()
		if json.Valid(m.Value) && decoder.Decode(&value) == nil {
			if scrubbed, changed := r.value(value, false); changed {
				m.Value, _ = json.Marshal(scrubbed)
			}
		}
		out.Metrics = append(out.Metrics, m)
	}
	return out
}

// value copies only changed containers, leaving the snapshot and untouched JSON
// values intact. Numbers decoded from metric values retain their original tokens.
func (r *redactor) value(v any, network bool) (any, bool) {
	switch v := v.(type) {
	case string:
		out := r.text(r.virtualIf(network, v))
		return out, out != v
	case map[string]any:
		out := v
		changed := false
		for key, value := range v {
			if scrubbed, modified := r.value(value, network); modified {
				if !changed {
					out = maps.Clone(v)
					changed = true
				}
				out[key] = scrubbed
			}
		}
		return out, changed
	case []any:
		if text, ok := journalText(v); ok {
			if out := r.text(text); out != text {
				return out, true
			}
			return v, false
		}
		out := v
		changed := false
		for i, value := range v {
			if scrubbed, modified := r.value(value, network); modified {
				if !changed {
					out = slices.Clone(v)
					changed = true
				}
				out[i] = scrubbed
			}
		}
		return out, changed
	default:
		return v, false
	}
}

// journalText decodes a journal field holding non-printable bytes, such as a message with
// terminal controls. The journal writes those fields to JSON as an array of byte values
// (see "json" in journalctl(1)), so an identity inside one is not a string to scrub.
func journalText(v []any) (string, bool) {
	b := make([]byte, 0, len(v))
	for _, e := range v {
		n, ok := e.(json.Number)
		if !ok {
			return "", false
		}
		c, err := strconv.ParseUint(n.String(), 10, 8)
		if err != nil {
			return "", false
		}
		b = append(b, byte(c))
	}
	return reTerminalEscape.ReplaceAllString(string(b), ""), len(b) > 0
}

// reVirtualIf matches VPN/container/bridge interface names, which reveal network setup.
var reVirtualIf = regexp.MustCompile(`^(lo|tun[0-9]*|tap[0-9]*|utun[0-9]*|wg[0-9]*|tailscale[0-9]*|proton[0-9]*|nordlynx|ipsec[0-9]*|zt[a-z0-9]*|ppp[0-9]*|docker[0-9]*|veth.*|virbr[0-9]*|vnet[0-9]*|br-.*|cni[0-9]*|flannel.*|kube.*)$`)

func (r *redactor) virtualIf(network bool, s string) string {
	if !network || !reVirtualIf.MatchString(s) {
		return s
	}
	r.removed["virtual interface"]++
	return "[virtual-if]"
}

func dropped(name string) bool {
	if slices.Contains(droppedExact, name) {
		return true
	}
	for _, p := range droppedPrefix {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func (r *redactor) text(s string) string { return r.scrub(s, true) }

func (r *redactor) scrub(s string, emails bool) string {
	if s == "" {
		return s
	}
	s = r.byID(s) // before MAC/IP/email: a by-id name may contain hex, colons, or dots
	if emails {
		s = reEmail.ReplaceAllStringFunc(s, func(tok string) string {
			if reUnit.MatchString(tok) { // getty@tty1.service is a template unit, not an address
				return tok
			}
			r.removed["email"]++
			return "[email]"
		})
	}
	s = r.replace(reHome, s, "home path", "~")
	s = r.replace(reMAC, s, "MAC address", "[mac]") // before IPv6: a MAC also parses as hex groups
	s = r.addresses(s)
	for i, re := range r.literals {
		s = re.ReplaceAllStringFunc(s, func(tok string) string {
			r.removed[r.names[i]]++
			return reEscape.FindString(tok) + "[" + r.names[i] + "]"
		})
	}
	return s
}

// byID replaces everything after by-id/ or its systemd-escaped form by\x2did-
// with [serial], keeping any systemd unit suffix (such as .device) and trailing
// sentence punctuation.
func (r *redactor) byID(s string) string {
	return reByID.ReplaceAllStringFunc(s, func(tok string) string {
		var prefix string
		switch {
		case strings.HasPrefix(tok, "by-id/"):
			prefix = "by-id/"
		case strings.HasPrefix(tok, `by\\x2did-`):
			prefix = `by\\x2did-`
		default:
			prefix = `by\x2did-`
		}
		raw := tok[len(prefix):]
		body := strings.TrimRight(raw, ".:")
		trail := raw[len(body):]
		suffix := ""
		if prefix != "by-id/" {
			suffix = reUnit.FindString(body)
		}
		if len(body) == len(suffix) {
			return tok
		}
		r.removed["hardware serial"]++
		return prefix + "[serial]" + suffix + trail
	})
}

// texts scrubs a copy of each string, leaving the input slice untouched.
func (r *redactor) texts(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = r.text(v)
	}
	return out
}

func (r *redactor) addresses(s string) string {
	var out strings.Builder
	written := 0
	for offset := 0; offset < len(s); {
		match := reIPish.FindStringIndex(s[offset:])
		if match == nil {
			break
		}
		start, end := offset+match[0], offset+match[1]
		offset = end
		escaped := -1 // where the text after a systemd escape starts
		if start >= 2 && reEscape.MatchString(s[start-2:end]) {
			start += 2
			escaped = start
		}
		for start < end {
			candidate, ip := parseAddress(s[start:end])
			if ip != nil {
				at := start + strings.Index(s[start:end], candidate)
				// A hex-looking fragment inside a word is diagnostic text, not an IP:
				// std::string, core::panicking, and Unicode identifiers must survive.
				// Check around the parsed address so separators like "ip:" still count.
				before, _ := utf8.DecodeLastRuneInString(s[:at])
				after, _ := utf8.DecodeRuneInString(s[at+len(candidate):])
				if (at == escaped || !ipWord(before)) && !ipWord(after) {
					replacement, rule := "[ipv6]", "IPv6 address"
					if ip.To4() != nil {
						replacement, rule = "[ipv4]", "IPv4 address"
					}
					r.removed[rule]++
					out.WriteString(s[written:at])
					out.WriteString(replacement)
					written = at + len(candidate)
					offset = written // another address may follow in the same token
					break
				}
			}
			// The token may start with the end of a label ("de:" of "node:"), so retry
			// after its colon. "::" separates namespaces (core::f32::), not a label,
			// while ":::" is a label colon before a "::" IPv6 prefix (ip:::ffff:192.0.2.7).
			_, rest, ok := strings.Cut(s[start:end], ":")
			if !ok || (strings.HasPrefix(rest, ":") && !strings.HasPrefix(rest, "::")) {
				break // versions, times, unit names
			}
			start = end - len(rest)
		}
	}
	if written == 0 {
		return s
	}
	out.WriteString(s[written:])
	return out.String()
}

// parseAddress returns the address in tok and its exact text, or a nil IP.
func parseAddress(tok string) (string, net.IP) {
	// Keep meaningful IPv6 compression before trying colon punctuation.
	for _, candidate := range []string{tok, strings.Trim(tok, "."), strings.Trim(tok, ".:")} {
		if ip := net.ParseIP(candidate); ip != nil {
			return candidate, ip
		}
	}
	// Bare IPv4 may be followed by a port, a port mapping, or another address.
	// Unbracketed IPv6 is parsed above as a complete address.
	host, _, _ := strings.Cut(strings.Trim(tok, ".:"), ":")
	if ip := net.ParseIP(host); ip != nil {
		return host, ip
	}
	return "", nil
}

func ipWord(r rune) bool {
	return unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.Pc) || r == '\u200c' || r == '\u200d'
}

// replace rewrites each match to with, keeping a systemd escape the match starts with.
func (r *redactor) replace(re *regexp.Regexp, s, rule, with string) string {
	return re.ReplaceAllStringFunc(s, func(tok string) string {
		r.removed[rule]++
		return reEscape.FindString(tok) + with
	})
}

// largestFamily returns the metric family contributing the most bytes, ties by name.
func largestFamily(d document) string {
	size := map[string]int{}
	add := func(ms []snapshot.Metric) {
		for _, m := range ms {
			b, _ := json.Marshal(m)
			size[m.Name] += len(b)
		}
	}
	add(d.System.Metrics)
	if d.User != nil {
		add(d.User.Metrics)
	}
	names := make([]string, 0, len(size))
	for n := range size {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		if size[names[i]] != size[names[j]] {
			return size[names[i]] > size[names[j]]
		}
		return names[i] < names[j]
	})
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

func without(ms []snapshot.Metric, fam string) []snapshot.Metric {
	return slices.DeleteFunc(slices.Clone(ms), func(m snapshot.Metric) bool { return m.Name == fam })
}
