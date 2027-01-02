package privacy

import (
	"bytes"
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/projectbluefin/bluefin-report/internal/snapshot"
)

type leakCase struct {
	name          string
	planted       string
	secrets       []string
	networkOnly   bool
	skipExtEmails bool
	host          string // "" means cedar-ws01
}

// journalBytes is how the journal writes a field with non-printable bytes to JSON.
func journalBytes(s string) []int {
	out := make([]int, len(s))
	for i := range len(s) {
		out[i] = int(s[i])
	}
	return out
}

// TestPrivacyLeakGate plants every identity class in multiple spellings across
// system metrics, user metrics, extras, and the issue summary, and fails if any
// planted secret survives in the payload returned by Build.
func TestPrivacyLeakGate(t *testing.T) {
	origHost := hostname
	origIDs := localIDs
	t.Cleanup(func() {
		hostname = origHost
		localIDs = origIDs
	})

	dir := t.TempDir()
	machineIDFile := filepath.Join(dir, "machine-id")
	bootIDFile := filepath.Join(dir, "boot_id")
	if err := os.WriteFile(machineIDFile, []byte("a1b2c3d4e5f60718293a4b5c6d7e8f90\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bootIDFile, []byte("11223344-5566-7788-99aa-bbccddeeff00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	localIDs = []struct{ name, rule, path string }{
		{"io.systemd.Basic.MachineID", "machine ID", machineIDFile},
		{"io.systemd.Basic.BootID", "boot ID", bootIDFile},
	}

	const username = "dana-smith"
	droppedSecrets := []string{
		"cedar-ws01",
		"a1b2c3d4e5f60718293a4b5c6d7e8f90",
		"11223344-5566-7788-99aa-bbccddeeff00",
		"112233445566778899aabbccddeeff00",
		"SecretRoom42",
		"SYSSER9988",
		"deadbeef-1111-2222-3333-444455556666",
		"UniqueSigningKeyMaterial",
	}

	cases := []leakCase{
		// 1. Username
		{name: "username/plain", planted: "session opened for dana-smith", secrets: []string{"dana-smith", "dana"}},
		{name: "username/systemd-escaped", planted: `var-home-dana\x2dsmith-vault.mount`, secrets: []string{"dana", "smith"}},
		{name: "username/unit-plain", planted: "home-dana-smith.mount", secrets: []string{"dana", "smith"}},
		{name: "username/after-systemd-escape", planted: `mnt-backup\x2ddana\x2dsmith.mount`, secrets: []string{"dana", "smith"}},

		// 2. Hostname
		{name: "hostname/plain", planted: "login on cedar-ws01 failed", secrets: []string{"cedar-ws01", "cedar"}},
		{name: "hostname/systemd-escaped", planted: `app-cedar\x2dws01.scope`, secrets: []string{"cedar", "ws01"}},
		{name: "hostname/unit-prefix", planted: "cedar-ws01-backup.service", secrets: []string{"cedar-ws01"}},
		{name: "hostname/after-systemd-escape", planted: `mnt-nas\x2dcedar\x2dws01.mount`, secrets: []string{"cedar", "ws01"}},
		{name: "hostname/full-name", host: "maple-ws02.example.com", planted: "login on maple-ws02.example.com failed", secrets: []string{"maple", "ws02", "example.com"}},
		{name: "hostname/first-label-of-full-name", host: "maple-ws02.example.com", planted: `name conflict on maple-ws02, app-maple\x2dws02.scope`, secrets: []string{"maple", "ws02"}},

		// 3. Machine ID
		{name: "machine-id/hex32", planted: "machine a1b2c3d4e5f60718293a4b5c6d7e8f90 booted", secrets: []string{"a1b2c3d4e5f60718293a4b5c6d7e8f90"}},
		{name: "machine-id/journal-field", planted: "_MACHINE_ID=a1b2c3d4e5f60718293a4b5c6d7e8f90", secrets: []string{"a1b2c3d4e5f60718293a4b5c6d7e8f90"}},
		{name: "machine-id/after-systemd-escape", planted: `srv-id\x2da1b2c3d4e5f60718293a4b5c6d7e8f90.mount`, secrets: []string{"a1b2c3d4e5f60718293a4b5c6d7e8f90"}},

		// 4. Boot ID
		{name: "boot-id/uuid", planted: "boot 11223344-5566-7788-99aa-bbccddeeff00 started", secrets: []string{"11223344-5566-7788-99aa-bbccddeeff00", "bbccddeeff00"}},
		{name: "boot-id/hex32-cursor", planted: "s=1a2b;i=4f;b=112233445566778899aabbccddeeff00;m=1", secrets: []string{"112233445566778899aabbccddeeff00", "bbccddeeff00"}},

		// 5. IPv4
		{name: "ipv4/bare", planted: "peer 198.51.100.42 disconnected", secrets: []string{"198.51.100.42"}},
		{name: "ipv4/port", planted: "connect 198.51.100.42:443 refused", secrets: []string{"198.51.100.42"}},
		{name: "ipv4/bracketed-port", planted: "connect [198.51.100.42]:443 refused", secrets: []string{"198.51.100.42"}},
		{name: "ipv4/after-hex-label", planted: "node:198.51.100.42:8080 timeout", secrets: []string{"198.51.100.42"}},
		{name: "ipv4/mapped-ipv6", planted: "client ::ffff:198.51.100.42 closed", secrets: []string{"198.51.100.42"}},
		{name: "ipv4/mapped-after-label", planted: "node:::ffff:198.51.100.42 closed", secrets: []string{"198.51.100.42"}},
		{name: "ipv4/unit-instance", planted: "sshd@7-198.51.100.42:22-198.51.100.99:54321.service", secrets: []string{"198.51.100.42", "198.51.100.99"}},
		{name: "ipv4/after-systemd-escape", planted: `mnt-nas\x2d198.51.100.42.mount`, secrets: []string{"198.51.100.42"}},

		// 6. IPv6
		{name: "ipv6/full", planted: "route 2001:db8:85a3:1:2:8a2e:370:7334 unreachable", secrets: []string{"2001:db8:85a3", "8a2e:370:7334"}},
		{name: "ipv6/compressed", planted: "peer 2001:db8:cafe::42 reset", secrets: []string{"2001:db8:cafe"}},
		{name: "ipv6/bracketed-port", planted: "dial [2001:db8:cafe::42]:443 failed", secrets: []string{"2001:db8:cafe"}},
		{name: "ipv6/after-hex-label", planted: "iface:2001:db8:cafe::42 down", secrets: []string{"2001:db8:cafe"}},
		{name: "ipv6/link-local-zone", planted: "neighbor fe80::1a2b:3c4d:5e6f:7a8b%wlp2s0 stale", secrets: []string{"1a2b:3c4d:5e6f:7a8b"}},

		// 7. MAC address
		{name: "mac/colon", planted: "link 02:00:5e:10:20:30 down", secrets: []string{"02:00:5e:10:20:30"}},
		{name: "mac/enx-interface", planted: "sys-subsystem-net-devices-enx02005e102030.device", secrets: []string{"02005e102030"}},
		{name: "mac/wlx-interface", planted: "device (wlx02005e102030): disconnected", secrets: []string{"02005e102030"}},
		{name: "mac/wwx-interface", planted: "modem wwx02005E102030 offline", secrets: []string{"02005E102030"}},
		{name: "mac/bluez-dev-path", planted: "/org/bluez/hci0/dev_02_00_5E_10_20_30/sep1", secrets: []string{"02_00_5E_10_20_30"}},
		{name: "mac/pipewire-bluez", planted: "bluez_output.02_00_5e_10_20_30.1 failed", secrets: []string{"02_00_5e_10_20_30"}},
		{name: "mac/after-systemd-escape", planted: `mnt-nas\x2d02:00:5e:10:20:30.mount`, secrets: []string{"02:00:5e:10:20:30"}},
		{name: "mac/enx-after-systemd-escape", planted: `foo\x2denx02005e102030.service`, secrets: []string{"02005e102030"}},

		// 8. Disk / hardware serial
		{name: "disk-serial/dev-disk-by-id", planted: "/dev/disk/by-id/nvme-ExampleDisk_1TB_S4SERIAL0001-part1: I/O error", secrets: []string{"S4SERIAL0001"}},
		{name: "disk-serial/dev-serial-by-id", planted: "/dev/serial/by-id/usb-FTDI_UART_A5SERIAL01-if00", secrets: []string{"A5SERIAL01"}},
		{name: "disk-serial/systemd-unit", planted: `dev-disk-by\x2did-nvme\x2dExampleDisk_1TB_S4SERIAL0001.device`, secrets: []string{"S4SERIAL0001"}},
		{name: "disk-serial/systemd-wwn-unit", planted: `dev-disk-by\x2did-wwn\x2d0x5000000000000099.device`, secrets: []string{"5000000000000099"}},
		{name: "disk-serial/double-escaped-json", planted: `{"unit":"dev-disk-by\\x2did-nvme\\x2dExampleDisk_1TB_S4SERIAL0001.device"}`, secrets: []string{"S4SERIAL0001"}},

		// 9. Email (gnomeExtensions preserves extension IDs that look like emails)
		{name: "email/plain", planted: "owner reporter.private@example.invalid notified", secrets: []string{"reporter.private", "example.invalid"}, skipExtEmails: true},
		{name: "email/angle-brackets", planted: "From: <reporter.private@example.invalid>", secrets: []string{"reporter.private", "example.invalid"}, skipExtEmails: true},

		// 10. Home path (distinct from Options.Username to exercise reHome directly)
		{name: "home-path/with-slash", planted: "cannot open /home/homeowner/.config/app", secrets: []string{"homeowner"}},
		{name: "home-path/var-home-with-slash", planted: "cannot open /var/home/homeowner/.local/share/app", secrets: []string{"homeowner"}},
		{name: "home-path/no-trailing-slash", planted: "cannot chdir to /home/homeowner: No such file", secrets: []string{"homeowner"}},
		{name: "home-path/var-home-no-trailing-slash", planted: "HOME=/var/home/homeowner", secrets: []string{"homeowner"}},

		// 11. Network name (networkLog-only scrubbing)
		{name: "network-name/simple", planted: "Activation: failed for connection 'Oak Street WiFi'", secrets: []string{"Oak Street WiFi"}, networkOnly: true},
		{name: "network-name/apostrophe", planted: "Activation: failed for connection 'Dana's Flat 12 Oak Street'", secrets: []string{"Dana", "Oak Street"}, networkOnly: true},
		{name: "network-name/trailing-apostrophe", planted: "Activation: failed for connection 'The Joneses' House'", secrets: []string{"Joneses", "House"}, networkOnly: true},
	}

	checkNoLeak := func(t *testing.T, label string, p Payload, secrets []string) {
		t.Helper()
		payload := string(p.JSON)
		var compact bytes.Buffer
		if err := json.Compact(&compact, p.JSON); err != nil {
			t.Fatal(err)
		}
		compactJSON := compact.String()
		for _, secret := range secrets {
			encoded, err := json.Marshal(journalBytes(secret))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(compactJSON, strings.Trim(string(encoded), "[]")) {
				t.Errorf("%s: JSON payload leaked %q as a byte array", label, secret)
			}
			if strings.Contains(payload, secret) {
				t.Errorf("%s: JSON payload leaked %q", label, secret)
			}
			for k, v := range p.Extras {
				if strings.Contains(v, secret) {
					t.Errorf("%s: extras[%q] leaked %q: %q", label, k, secret, v)
				}
			}
			for _, u := range p.Summary.FailedUnits {
				if strings.Contains(u, secret) {
					t.Errorf("%s: Summary.FailedUnits leaked %q: %q", label, secret, u)
				}
			}
			for _, w := range p.Summary.Warnings {
				if strings.Contains(w, secret) {
					t.Errorf("%s: Summary.Warnings leaked %q: %q", label, secret, w)
				}
			}
			for _, u := range p.Summary.Unreachable {
				if strings.Contains(u, secret) {
					t.Errorf("%s: Summary.Unreachable leaked %q: %q", label, secret, u)
				}
			}
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := cmp.Or(tc.host, "cedar-ws01")
			hostname = func() (string, error) { return host, nil }
			dropped := []snapshot.Metric{
				metric("io.systemd.Basic.Hostname", "", host),
				metric("io.systemd.Basic.MachineID", "", "a1b2c3d4e5f60718293a4b5c6d7e8f90"),
				metric("io.systemd.Basic.BootID", "", "11223344-5566-7788-99aa-bbccddeeff00"),
				metric("io.systemd.Basic.MachineInfo.LOCATION", "", "SecretRoom42"),
				metric("io.systemd.Basic.SMBIOS.SystemSerialNumber", "", "SYSSER9988"),
				metric("io.systemd.Basic.SMBIOS.SystemUUID", "", "deadbeef-1111-2222-3333-444455556666"),
				metric("io.systemd.Report.SignPlain.PublicKey", "", "UniqueSigningKeyMaterial"),
			}

			allSecrets := append(append([]string(nil), droppedSecrets...), tc.secrets...)

			if tc.networkOnly {
				s := snapshot.Snapshot{System: snapshot.Report{MediaType: "application/vnd.io.systemd.report", Metrics: dropped}}
				p, err := Build(s, Options{Username: username, Extras: map[string]string{"networkLog": tc.planted}})
				if err != nil {
					t.Fatalf("Build failed: %v", err)
				}
				checkNoLeak(t, "networkLog", p, allSecrets)
				return
			}

			journalVal, err := json.Marshal(map[string]any{"MESSAGE": tc.planted})
			if err != nil {
				t.Fatal(err)
			}
			colored, err := json.Marshal(map[string]any{"MESSAGE": journalBytes("\x1b[31m" + tc.planted + "\x1b[0m")})
			if err != nil {
				t.Fatal(err)
			}
			sysMetrics := append(dropped,
				snapshot.Metric{Name: "io.systemd.Journal.HighPriorityMessage", Object: "colored", Value: colored},
				metric("io.systemd.Manager.UnitActiveState", tc.planted, "failed"),
				snapshot.Metric{
					Name:   "io.systemd.Journal.HighPriorityMessage",
					Object: tc.planted,
					Fields: map[string]any{"msg": tc.planted, "nested": []any{tc.planted}},
					Value:  journalVal,
				},
			)
			userMetrics := []snapshot.Metric{
				metric("io.systemd.Manager.UnitActiveState", tc.planted, "failed"),
				{
					Name:   "io.systemd.Journal.Message",
					Object: tc.planted,
					Fields: map[string]any{"msg": tc.planted},
					Value:  str(tc.planted),
				},
			}
			extras := map[string]string{
				"bootErrors": tc.planted,
				"networkLog": tc.planted,
			}
			if !tc.skipExtEmails {
				extras["gnomeExtensions"] = tc.planted
			}
			s := snapshot.Snapshot{
				System:   snapshot.Report{MediaType: "application/vnd.io.systemd.report", Metrics: sysMetrics},
				User:     snapshot.Report{Metrics: userMetrics},
				Warnings: []string{"Unable to connect to source: " + tc.planted},
			}

			p, err := Build(s, Options{Username: username, IncludeUser: true, Extras: extras})
			if err != nil {
				t.Fatalf("Build (IncludeUser=true) failed: %v", err)
			}
			checkNoLeak(t, "IncludeUser=true", p, allSecrets)

			pNoUser, err := Build(s, Options{Username: username, IncludeUser: false, Extras: extras})
			if err != nil {
				t.Fatalf("Build (IncludeUser=false) failed: %v", err)
			}
			checkNoLeak(t, "IncludeUser=false", pNoUser, allSecrets)
		})
	}
}
