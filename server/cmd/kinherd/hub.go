// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"
)

// hubClient talks to a hub's admin API.
type hubClient struct {
	base, key string
	http      *http.Client
}

func hubFlags(fs *flag.FlagSet) func() (*hubClient, error) {
	def := os.Getenv("AIGW_HUB")
	if def == "" {
		def = "http://localhost:8080"
	}
	hub := fs.String("hub", def, "hub base URL (env AIGW_HUB)")
	keyFile := fs.String("admin-key-file", os.Getenv("AIGW_ADMIN_KEY_FILE"), "file with the hub admin key (env AIGW_ADMIN_KEY_FILE; or AIGW_ADMIN_KEY)")
	return func() (*hubClient, error) {
		key := os.Getenv("AIGW_ADMIN_KEY")
		if *keyFile != "" {
			b, err := os.ReadFile(*keyFile)
			if err != nil {
				return nil, err
			}
			key = strings.TrimSpace(string(b))
		}
		if key == "" {
			return nil, errors.New("no admin key: set AIGW_ADMIN_KEY or -admin-key-file")
		}
		if err := checkAdminURL(*hub); err != nil {
			return nil, err
		}
		return &hubClient{base: strings.TrimRight(*hub, "/"), key: key, http: &http.Client{CheckRedirect: noRedirect}}, nil
	}
}

// noRedirect ends a request that is answered with a redirect: checkAdminURL looked at the address given with -hub only,
// and a redirected POST would arrive as a GET and look done.
func noRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("the hub's address redirects to %s://%s: give the hub's own address with -hub", req.URL.Scheme, req.URL.Host)
}

// checkAdminURL refuses to send the admin key in clear text: an http:// hub URL is accepted only for a loopback
// host (localhost, 127.0.0.0/8, ::1), where the request never leaves the machine.
func checkAdminURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("hub URL %q is not a URL like https://hub.example", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("refusing to send the admin key over plain http to %s: use https://%s (or an SSH tunnel to http://localhost)", u.Host, u.Host)
	default:
		return fmt.Errorf("hub URL %q: scheme must be https (http only for localhost)", raw)
	}
}

func isLoopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	if e.Code == "" { // not the hub's own error format, for example a proxy's
		return fmt.Sprintf("hub: HTTP %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("hub: HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

// send makes a request; an answer that is not a success is an apiError. The caller closes the body.
func (c *hubClient) send(method, path, ctype string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		var e struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		if e.Error.Message == "" {
			e.Error.Message = strings.TrimSpace(string(b))
		}
		return nil, &apiError{res.StatusCode, e.Error.Code, e.Error.Message}
	}
	return res, nil
}

// do sends a request and decodes a JSON answer into out (when non-nil).
func (c *hubClient) do(method, path, ctype string, body io.Reader, out any) error {
	res, err := c.send(method, path, ctype, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (c *hubClient) postJSON(path string, in, out any) error {
	b, _ := json.Marshal(in)
	return c.do("POST", path, "application/json", bytes.NewReader(b), out)
}

// tarDir streams the regular, non-hidden files directly inside dir as a tar archive (not *.md notes).
func tarDir(dir string, w io.WriteCloser) error {
	defer w.Close()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(w)
	for _, e := range ents {
		if !e.Type().IsRegular() || strings.HasPrefix(e.Name(), ".") || strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: e.Name(), Mode: 0o644, Size: fi.Size(), ModTime: fi.ModTime(), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			return err
		}
		_, err = io.Copy(tw, f)
		f.Close()
		if err != nil {
			return err
		}
	}
	return tw.Close()
}

func packagePush(args []string, stdout, stderr io.Writer) error {
	fs := flags("package push", stderr)
	client := hubFlags(fs)
	replace := fs.Bool("replace", false, "overwrite the version if the hub already has it")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("package push: give one package directory (manifest.json + model file)")
	}
	c, err := client()
	if err != nil {
		return err
	}
	dir := fs.Arg(0)
	if _, err := os.Stat(filepath.Join(dir, "manifest.json")); err != nil {
		return fmt.Errorf("package push: %s has no manifest.json", dir)
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(tarDir(dir, nopCloser{pw})) }()
	path := "/v1/admin/packages"
	if *replace {
		path += "?replace=1"
	}
	var out struct {
		Package struct {
			ID, Version, KeyID string
			Size               int64
			Files              []struct {
				Name   string
				Size   int64
				SHA256 string
			}
		} `json:"package"`
	}
	start := time.Now()
	if err := c.do("POST", path, "application/x-tar", pr, &out); err != nil {
		return err
	}
	p := out.Package
	fmt.Fprintf(stdout, "stored    %s %s (%d files, %.1f MB, keyId %s) in %s\n", p.ID, p.Version, len(p.Files), float64(p.Size)/(1<<20), p.KeyID,
		time.Since(start).Round(time.Millisecond))
	return nil
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

func recipePush(args []string, stdout, stderr io.Writer) error {
	fs := flags("recipe push", stderr)
	client := hubFlags(fs)
	replace := fs.Bool("replace", false, "overwrite the recipe version if the hub already has it")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("recipe push: give at least one signed recipe file")
	}
	c, err := client()
	if err != nil {
		return err
	}
	for _, f := range fs.Args() {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		path := "/v1/admin/recipes"
		if *replace {
			path += "?replace=1"
		}
		ct := "application/yaml"
		if t := bytes.TrimSpace(b); len(t) > 0 && t[0] == '{' {
			ct = "application/json"
		}
		var out struct {
			Recipe struct {
				ID      string `json:"id"`
				Version int    `json:"version"`
				KeyID   string `json:"keyId"`
			} `json:"recipe"`
			Pushed int `json:"pushedTo"`
		}
		if err := c.do("POST", path, ct, bytes.NewReader(b), &out); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		fmt.Fprintf(stdout, "stored    %s v%d (keyId %s), pushed to %d connected nodes\n", out.Recipe.ID, out.Recipe.Version, out.Recipe.KeyID, out.Pushed)
	}
	return nil
}

type pairing struct {
	ID        int64     `json:"id"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	ExpiresAt time.Time `json:"expiresAt"`
	QR        string    `json:"qr"`
	Hub       string    `json:"hub"`
}

func (c *hubClient) createPairing(name string, ttl int) (pairing, error) {
	var p pairing
	err := c.postJSON("/v1/admin/pairings", map[string]any{"name": name, "ttlMin": ttl}, &p)
	return p, err
}

func pair(args []string, stdout, stderr io.Writer) error {
	fs := flags("pair", stderr)
	client := hubFlags(fs)
	name := fs.String("name", "", "node name for the new key (default: the name the node asks for)")
	ttl := fs.Int("ttl", 15, "minutes the code stays valid")
	noQR := fs.Bool("no-qr", false, "do not print the QR code")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := client()
	if err != nil {
		return err
	}
	p, err := c.createPairing(*name, *ttl)
	if err != nil {
		return err
	}
	if !*noQR {
		q, err := qrcode.New(p.QR, qrcode.Medium)
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, q.ToSmallString(false))
	}
	fmt.Fprintf(stdout, "code      %s   (one-time, expires %s)\npayload   %s\n", p.Code, p.ExpiresAt.Local().Format("15:04:05"), p.QR)
	return nil
}

type matchAnswer struct {
	Recipes []json.RawMessage `json:"recipes"`
	Matches []struct {
		ID      string `json:"id"`
		Version int    `json:"version"`
		Title   string `json:"title"`
		Score   int    `json:"score"`
		Flavor  string `json:"flavor"`
		Adapter string `json:"adapter"`
	} `json:"matches"`
}

func (c *hubClient) match(dev any) (matchAnswer, error) {
	var m matchAnswer
	err := c.postJSON("/v1/admin/recipes/match", map[string]any{"device": dev}, &m)
	return m, err
}

func printMatches(w io.Writer, m matchAnswer) {
	if len(m.Matches) == 0 {
		fmt.Fprintln(w, "recipes   none match this device")
		return
	}
	sort.SliceStable(m.Matches, func(i, j int) bool { return m.Matches[i].Score > m.Matches[j].Score })
	for i, x := range m.Matches {
		mark := " "
		if i == 0 {
			mark = "*"
		}
		fmt.Fprintf(w, "recipe  %s %s v%d (score %d, %s/%s): %s\n", mark, x.ID, x.Version, x.Score, x.Adapter, x.Flavor, x.Title)
	}
}
