// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// adbDevice is the hello-style device fingerprint read with adb, mirroring the app's NodeDevice.
type adbDevice struct {
	Manufacturer string   `json:"manufacturer"`
	Model        string   `json:"model"`
	SoC          string   `json:"soc"`
	OS           string   `json:"os"`
	OSVersion    string   `json:"osVersion"`
	SDKInt       int      `json:"sdkInt"`
	ABI          []string `json:"abi"`
	RAMMB        int      `json:"ramMB"`
}

// devicePollEvery is how often device add asks the hub whether the app redeemed the code and came online; tests
// shorten it.
var devicePollEvery = 2 * time.Second

var propRe = regexp.MustCompile(`^\[([^\]]+)\]: \[(.*)\]$`)

// parseGetprop reads `adb shell getprop` output.
func parseGetprop(out string) map[string]string {
	props := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		if m := propRe.FindStringSubmatch(strings.TrimSpace(sc.Text())); m != nil {
			props[m[1]] = m[2]
		}
	}
	return props
}

// fingerprint builds the device object from getprop and /proc/meminfo, as NodeDevice.java does.
func fingerprint(props map[string]string, meminfo string) adbDevice {
	d := adbDevice{Manufacturer: props["ro.product.manufacturer"], Model: props["ro.product.model"], OSVersion: props["ro.build.version.release"]}
	d.SDKInt, _ = strconv.Atoi(props["ro.build.version.sdk"])
	known := func(s string) bool { return s != "" && s != "unknown" }
	switch sm, sman := props["ro.soc.model"], props["ro.soc.manufacturer"]; {
	case d.SDKInt >= 31 && known(sm) && known(sman):
		d.SoC = sman + " " + sm
	case d.SDKInt >= 31 && known(sm):
		d.SoC = sm
	case props["ro.board.platform"] != "":
		d.SoC = props["ro.board.platform"]
	default:
		d.SoC = props["ro.hardware"]
	}
	d.OS = fmt.Sprintf("Android %s (API %d)", d.OSVersion, d.SDKInt)
	for _, a := range strings.Split(props["ro.product.cpu.abilist"], ",") {
		if a = strings.TrimSpace(a); a != "" {
			d.ABI = append(d.ABI, a)
		}
	}
	if len(d.ABI) == 0 && props["ro.product.cpu.abi"] != "" {
		d.ABI = []string{props["ro.product.cpu.abi"]}
	}
	for _, l := range strings.Split(meminfo, "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "MemTotal:" {
			kb, _ := strconv.Atoi(f[1])
			d.RAMMB = kb / 1024
		}
	}
	return d
}

type adb struct {
	bin, serial string
	stderr      io.Writer
}

func (a adb) run(args ...string) (string, error) {
	full := append([]string{"-s", a.serial}, args...)
	cmd := exec.Command(a.bin, full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("adb %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func (a adb) fingerprint() (adbDevice, error) {
	props, err := a.run("shell", "getprop")
	if err != nil {
		return adbDevice{}, err
	}
	mem, _ := a.run("shell", "cat", "/proc/meminfo")
	d := fingerprint(parseGetprop(props), mem)
	if d.Manufacturer == "" || d.Model == "" {
		return d, errors.New("adb getprop gave no ro.product.manufacturer / ro.product.model")
	}
	return d, nil
}

// shellQuote quotes s for the device's sh (adb shell joins its arguments into one command line).
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// apkFor picks the APK for flavor: -apk-<flavor>, else -apk with {flavor} substituted.
func apkFor(flavor, apk string, perFlavor map[string]string) string {
	if p := perFlavor[flavor]; p != "" {
		return p
	}
	return strings.ReplaceAll(apk, "{flavor}", flavor)
}

// fetch returns a local path for an APK path or http(s) URL (downloaded to a temporary file).
func fetch(src string, stdout io.Writer) (string, func(), error) {
	if !strings.HasPrefix(src, "http://") && !strings.HasPrefix(src, "https://") {
		if _, err := os.Stat(src); err != nil {
			return "", nil, err
		}
		return src, func() {}, nil
	}
	fmt.Fprintf(stdout, "download  %s\n", src)
	res, err := http.Get(src) //nolint:gosec // operator-supplied URL
	if err != nil {
		return "", nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", nil, fmt.Errorf("download %s: HTTP %d", src, res.StatusCode)
	}
	f, err := os.CreateTemp("", "aigw-*.apk")
	if err != nil {
		return "", nil, err
	}
	if _, err := io.Copy(f, res.Body); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", nil, err
	}
	f.Close()
	return f.Name(), func() { os.Remove(f.Name()) }, nil
}

const appComponent = "dev.kinherd.app/.MainActivity"

// The Android node's provisioning file: read (and deleted) by the app when it starts (docs/PAIRING.md).
const (
	provisioningDir  = "/sdcard/Android/data/dev.kinherd.app/files"
	provisioningPath = provisioningDir + "/pairing-request.json"
)

// pushProvisioning writes the pairing payload to pairing-request.json and pushes that single file into the
// app's external files directory (pushing a directory there fails on some devices).
func pushProvisioning(a adb, payload string) error {
	tmp, err := os.MkdirTemp("", "aigw-pair-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	local := filepath.Join(tmp, "pairing-request.json")
	if err := os.WriteFile(local, []byte(payload+"\n"), 0o600); err != nil {
		return err
	}
	if _, err := a.run("shell", "mkdir", "-p", provisioningDir); err != nil {
		return err
	}
	_, err = a.run("push", local, provisioningPath)
	return err
}

func deviceAdd(args []string, stdout, stderr io.Writer) error {
	fs := flags("device add", stderr)
	client := hubFlags(fs)
	serial := fs.String("adb", "", "adb serial of the device (adb devices; host:port for network adb)")
	adbBin := fs.String("adb-path", "adb", "adb binary")
	apk := fs.String("apk", "", "APK path or URL; {flavor} is replaced by the recipe's flavor (nnapi, litert2)")
	apkNNAPI := fs.String("apk-nnapi", "", "APK for flavor nnapi (overrides -apk)")
	apkLiteRT2 := fs.String("apk-litert2", "", "APK for flavor litert2 (overrides -apk)")
	flavorFlag := fs.String("flavor", "", "force a flavor instead of the best recipe's")
	name := fs.String("name", "", "node name (default: model name, lower-case)")
	noInstall := fs.Bool("no-install", false, "skip installing the APK")
	viaIntent := fs.Bool("intent", false, "pass the payload in the MainActivity \"pair\" intent extra instead of the provisioning file (needs on-screen confirmation)")
	ttl := fs.Int("ttl", 15, "pairing code lifetime in minutes")
	wait := fs.Duration("wait", 3*time.Minute, "how long to wait for the node to come online (0 = do not wait)")
	approve := fs.Bool("approve", true, "approve the key that redeemed this pairing when its fingerprint matches the adb device")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *serial == "" {
		return errors.New("device add: -adb SERIAL is required")
	}
	c, err := client()
	if err != nil {
		return err
	}
	a := adb{bin: *adbBin, serial: *serial, stderr: stderr}

	// 1. Fingerprint.
	dev, err := a.fingerprint()
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "device    %s %s · %s · %s · %s · %d MB\n", dev.Manufacturer, dev.Model, dev.SoC, dev.OS, strings.Join(dev.ABI, ","), dev.RAMMB)

	// 2. Recipe.
	m, err := c.match(dev)
	if err != nil {
		return err
	}
	printMatches(stdout, m)
	flavor := *flavorFlag
	if flavor == "" && len(m.Matches) > 0 {
		flavor = m.Matches[0].Flavor
	}
	if flavor == "" {
		flavor = "litert2"
		fmt.Fprintln(stdout, "flavor    no recipe names one; using litert2")
	}

	// 3. Install.
	if !*noInstall {
		src := apkFor(flavor, *apk, map[string]string{"nnapi": *apkNNAPI, "litert2": *apkLiteRT2})
		if src == "" {
			return fmt.Errorf("device add: no APK for flavor %s (give -apk, -apk-%s or -no-install)", flavor, flavor)
		}
		local, cleanup, err := fetch(src, stdout)
		if err != nil {
			return err
		}
		defer cleanup()
		fmt.Fprintf(stdout, "install   %s (flavor %s)\n", filepath.Base(local), flavor)
		if out, err := a.run("install", "-r", local); err != nil {
			if strings.Contains(out, "INSTALL_FAILED_UPDATE_INCOMPATIBLE") {
				return fmt.Errorf("%w\n(the installed app is signed with another key: uninstall it first, which drops its settings)", err)
			}
			return err
		}
	}

	// 4. Pair.
	nodeName := *name
	if nodeName == "" {
		nodeName = strings.Trim(regexp.MustCompile(`[^a-z0-9._-]+`).ReplaceAllString(strings.ToLower(dev.Model), "-"), "-")
	}
	p, err := c.createPairing(nodeName, *ttl)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "pairing   code %s for node %q (expires %s)\n", p.Code, nodeName, p.ExpiresAt.Local().Format("15:04:05"))
	if *viaIntent {
		// Opt-in fallback: the app asks for on-screen confirmation before it uses an intent payload.
		if _, err := a.run("shell", "am", "start", "-n", appComponent, "--es", "pair", shellQuote(p.QR)); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "launched  the app with the pairing payload in the intent: confirm the pairing on the device's screen")
	} else {
		if err := pushProvisioning(a, p.QR); err != nil {
			return err
		}
		if _, err := a.run("shell", "am", "start", "-n", appComponent); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "provision %s pushed; app started\n", provisioningPath)
	}

	// 5. Approve exactly the key that redeemed this pairing, if its fingerprint is this device's.
	if *wait <= 0 {
		return nil
	}
	deadline := time.Now().Add(*wait)
	var st pairingState
	for {
		if err := c.do("GET", fmt.Sprintf("/v1/admin/pairings/%d", p.ID), "", nil, &st); err != nil {
			return err
		}
		if st.Status == "redeemed" {
			break
		}
		if st.Status == "expired" || time.Now().After(deadline) {
			return fmt.Errorf("device add: the app did not redeem the pairing code (status %s); check the app's status screen. A device that already has a hub takes no new pairing until its pairing is reset", st.Status)
		}
		time.Sleep(devicePollEvery)
	}
	fmt.Fprintf(stdout, "redeemed  by key %d as node %q\n", st.RedeemedKeyID, st.NodeName)
	if problems := fingerprintMismatch(dev, st.DeviceFingerprint); len(problems) > 0 {
		fmt.Fprintf(stdout, "WARNING   the node that redeemed the code does not look like %s:\n", *serial)
		for _, pr := range problems {
			fmt.Fprintf(stdout, "            %s\n", pr)
		}
		fmt.Fprintln(stdout, "          NOT approving it. Another device may have used the code: reject it on the hub's Nodes page.")
		return errors.New("device add: fingerprint mismatch; node left pending")
	}
	if st.Approval == "pending" {
		if !*approve {
			fmt.Fprintf(stdout, "pending   %s waits for approval on the hub's Nodes page\n", st.NodeName)
			return nil
		}
		if err := c.do("POST", fmt.Sprintf("/v1/admin/approvals/%d/approve", st.RedeemedKeyID), "", nil, nil); err != nil {
			return fmt.Errorf("device add: approving key %d: %w", st.RedeemedKeyID, err)
		}
		fmt.Fprintf(stdout, "approved  key %d (fingerprint matches the adb device)\n", st.RedeemedKeyID)
	}
	for time.Now().Before(deadline) {
		var nodes struct {
			Nodes []struct {
				Name      string `json:"name"`
				Reachable bool   `json:"reachable"`
			} `json:"nodes"`
		}
		if err := c.do("GET", "/v1/nodes", "", nil, &nodes); err == nil {
			for _, n := range nodes.Nodes {
				if n.Name == st.NodeName && n.Reachable {
					fmt.Fprintf(stdout, "online    %s is connected to the hub\n", st.NodeName)
					return nil
				}
			}
		}
		time.Sleep(devicePollEvery)
	}
	return fmt.Errorf("device add: %s did not come online within %s (check the app's status screen)", st.NodeName, *wait)
}

// pairingState is GET /v1/admin/pairings/{id}.
type pairingState struct {
	Status            string `json:"status"`
	RedeemedKeyID     int64  `json:"redeemedKeyId"`
	NodeName          string `json:"nodeName"`
	Approval          string `json:"approval"`
	DeviceFingerprint struct {
		Manufacturer string          `json:"manufacturer"`
		Model        string          `json:"model"`
		SoC          string          `json:"soc"`
		ABI          json.RawMessage `json:"abi"`
	} `json:"deviceFingerprint"`
}

// fingerprintMismatch compares what the redeeming node reported with what adb read: manufacturer, model and
// SoC must be equal (ignoring case and spaces at the ends), and the node's ABI(s) must be among the device's.
func fingerprintMismatch(adbDev adbDevice, fp struct {
	Manufacturer string          `json:"manufacturer"`
	Model        string          `json:"model"`
	SoC          string          `json:"soc"`
	ABI          json.RawMessage `json:"abi"`
}) []string {
	var out []string
	eq := func(field, a, b string) {
		if !strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) || strings.TrimSpace(b) == "" {
			out = append(out, fmt.Sprintf("%s: adb %q, node %q", field, a, b))
		}
	}
	eq("manufacturer", adbDev.Manufacturer, fp.Manufacturer)
	eq("model", adbDev.Model, fp.Model)
	eq("soc", adbDev.SoC, fp.SoC)
	var abis []string
	if len(fp.ABI) > 0 && fp.ABI[0] == '"' {
		var one string
		_ = json.Unmarshal(fp.ABI, &one)
		abis = []string{one}
	} else {
		_ = json.Unmarshal(fp.ABI, &abis)
	}
	if len(abis) == 0 {
		out = append(out, "abi: the node sent none")
	}
	for _, a := range abis {
		found := false
		for _, b := range adbDev.ABI {
			if strings.EqualFold(a, b) {
				found = true
			}
		}
		if !found {
			out = append(out, fmt.Sprintf("abi: node %q is not one of adb's %v", a, adbDev.ABI))
		}
	}
	return out
}

func recipeMatch(args []string, stdout, stderr io.Writer) error {
	fs := flags("recipe match", stderr)
	client := hubFlags(fs)
	serial := fs.String("adb", "", "adb serial of the device")
	adbBin := fs.String("adb-path", "adb", "adb binary")
	asJSON := fs.Bool("json", false, "print the matching signed recipes as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *serial == "" {
		return errors.New("recipe match: -adb SERIAL is required")
	}
	c, err := client()
	if err != nil {
		return err
	}
	dev, err := adb{bin: *adbBin, serial: *serial, stderr: stderr}.fingerprint()
	if err != nil {
		return err
	}
	m, err := c.match(dev)
	if err != nil {
		return err
	}
	if *asJSON {
		b, _ := json.MarshalIndent(m.Recipes, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return nil
	}
	printMatches(stdout, m)
	return nil
}
