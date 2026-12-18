package jaildeck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// Client talks to the JailDeck on this host over its unix socket, with a
// named token (JD-002, JD-003, JD-016). It is safe for concurrent use.
type Client struct {
	http  *http.Client
	token string
}

// New returns a client for the socket at path. The token is
// root-equivalent on this host: it is read from a 0400 file by the caller,
// never logged and never sent anywhere but the socket.
func New(socket, token string) *Client {
	var d net.Dialer
	return &Client{
		token: token,
		http: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return d.DialContext(ctx, "unix", socket)
				},
				MaxIdleConns:    2,
				IdleConnTimeout: 30 * time.Second,
			},
			// An exec can run for its whole timeout; a context bounds each call.
			Timeout: 0,
		},
	}
}

// Error is a response JailDeck refused, with its status and message.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("jaildeck: %d %s: %s", e.Status, http.StatusText(e.Status), e.Message)
}

// IsNotFound reports whether err is JailDeck's 404.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

type requestIDKey struct{}

// requestIDPattern is what JailDeck records; anything else it drops.
var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

// WithRequestID makes every call made with ctx send id as X-Request-Id, so
// JailDeck's audit entries carry it. The worker passes the operation id,
// which links both audit trails.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// Jail is a jail as JailDeck reports it.
type Jail struct {
	Name       string            `json:"name"`
	JID        string            `json:"jid"`
	Status     string            `json:"status"` // running or stopped
	Hostname   string            `json:"hostname"`
	IP         string            `json:"ip"`
	Path       string            `json:"path"`
	Properties map[string]string `json:"properties,omitempty"`
}

// Running reports whether the jail is running.
func (j Jail) Running() bool { return j.Status == "running" }

// Jails lists the host's jails.
func (c *Client) Jails(ctx context.Context) ([]Jail, error) {
	var js []Jail
	return js, c.do(ctx, http.MethodGet, "/api/jails", nil, &js)
}

// Network is a tenant network (JD-059), as far as the worker reads one.
type Network struct {
	Name   string `json:"name"`
	Bridge string `json:"bridge"`
}

// Networks is the host's tenant networks. Missing are those recorded
// whose bridge the host doesn't have: after a reboot that didn't restore
// them, every jail on one is cut off (#200).
type Networks struct {
	Networks []Network `json:"networks"`
	Missing  []Network `json:"missing"`
}

// Networks lists the host's tenant networks.
func (c *Client) Networks(ctx context.Context) (Networks, error) {
	var n Networks
	return n, c.do(ctx, http.MethodGet, "/api/networks", nil, &n)
}

// VMImage is one of the host's image templates for guests (JD-037).
type VMImage struct {
	Name string `json:"name"`
	// Ready is whether the image's @base exists: only then can a guest be
	// cloned from it.
	Ready bool `json:"ready"`
	// Size is the image's disk in bytes, the smallest a guest's can be.
	Size int64 `json:"size"`
}

// VMImages is the host's image templates.
type VMImages struct {
	Images []VMImage `json:"images"`
}

// VMImages lists the host's image templates.
func (c *Client) VMImages(ctx context.Context) (VMImages, error) {
	var i VMImages
	return i, c.do(ctx, http.MethodGet, "/api/vm-images", nil, &i)
}

// Jail shows one jail; IsNotFound(err) when there is none by that name.
func (c *Client) Jail(ctx context.Context, name string) (Jail, error) {
	var j Jail
	return j, c.do(ctx, http.MethodGet, "/api/jails/"+url.PathEscape(name), nil, &j)
}

// ExecRequest is a command to run as root in a jail: an argument array,
// never a shell line (JD-016).
type ExecRequest struct {
	Argv    []string          `json:"argv"`
	Env     map[string]string `json:"env,omitempty"`
	Timeout time.Duration     `json:"-"` // JailDeck's default, 60 s, when zero
}

// ExecResult is what the command did. A non-zero ExitCode is the command's
// failure, not the call's: Exec returns it without an error.
type ExecResult struct {
	ExitCode        int    `json:"exit_code"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
	TimedOut        bool   `json:"timed_out"`
	DurationMS      int64  `json:"duration_ms"`
}

// Exec runs a command in the jail.
func (c *Client) Exec(ctx context.Context, jail string, req ExecRequest) (ExecResult, error) {
	if len(req.Argv) == 0 {
		return ExecResult{}, errors.New("jaildeck: exec needs a command")
	}
	body := struct {
		ExecRequest
		Timeout string `json:"timeout,omitempty"`
	}{ExecRequest: req}
	if req.Timeout > 0 {
		body.Timeout = req.Timeout.String()
	}
	var r ExecResult
	return r, c.do(ctx, http.MethodPost, "/api/jails/"+url.PathEscape(jail)+"/exec", body, &r)
}

// SnapshotResult is what a snapshot call did. Snapshot is the full
// dataset@name of the jail's own dataset: what a destroy must confirm.
type SnapshotResult struct {
	Snapshot  string   `json:"snapshot"`
	Created   []string `json:"created"`
	Destroyed []string `json:"destroyed"`
	Existed   bool     `json:"existed,omitempty"`
}

// Snapshot takes the jail's dataset and its children, data included, at
// one point in time (zfs snapshot -r). Taking a name that exists is not an
// error: Existed says so, and a retry is safe.
func (c *Client) Snapshot(ctx context.Context, jail, name string) (SnapshotResult, error) {
	var r SnapshotResult
	return r, c.do(ctx, http.MethodPut, "/api/jails/"+url.PathEscape(jail)+"/snapshots/"+url.PathEscape(name), nil, &r)
}

// DestroySnapshot destroys what Snapshot took. confirm is the full
// dataset@name that Snapshot returned. A clone or a hold refuses it (409),
// and IsNotFound(err) when it is already gone.
func (c *Client) DestroySnapshot(ctx context.Context, jail, name, confirm string) (SnapshotResult, error) {
	var r SnapshotResult
	q := url.Values{"confirm": {confirm}}
	return r, c.do(ctx, http.MethodDelete,
		"/api/jails/"+url.PathEscape(jail)+"/snapshots/"+url.PathEscape(name)+"?"+q.Encode(), nil, &r)
}

// AuditEntry is one command JailDeck ran. Success is JailDeck's: it ran
// the command. For an exec, what the command did is ExitCode, TimedOut and
// DurationMS (JailDeck v0.18.1, jaildeck#141).
type AuditEntry struct {
	Timestamp  string `json:"timestamp"`
	Operation  string `json:"operation"`
	Target     string `json:"target"`
	Command    string `json:"command"`
	Success    bool   `json:"success"`
	RequestID  string `json:"request_id"`
	ExitCode   int    `json:"exit_code"`
	TimedOut   bool   `json:"timed_out"`
	DurationMS int64  `json:"duration_ms"`
}

// Audit lists JailDeck's audit entries for a request id, newest first.
func (c *Client) Audit(ctx context.Context, requestID string, limit int) ([]AuditEntry, error) {
	q := url.Values{"request_id": {requestID}, "limit": {strconv.Itoa(limit)}}
	var es []AuditEntry
	return es, c.do(ctx, http.MethodGet, "/api/audit?"+q.Encode(), nil, &es)
}

// maxResponse bounds what is read: an exec's output is capped by JailDeck,
// and nothing else is large.
const maxResponse = 8 << 20

// Template is a template as JailDeck reports it.
type Template struct {
	Name         string `json:"name"`
	Snapshot     string `json:"snapshot"`
	State        string `json:"state"` // ready when it can be cloned
	SupersededBy string `json:"superseded_by"`
}

// Template shows one template; IsNotFound(err) when there is none.
func (c *Client) Template(ctx context.Context, name string) (Template, error) {
	var t Template
	return t, c.do(ctx, http.MethodGet, "/api/templates/"+url.PathEscape(name), nil, &t)
}

// Reclone is what a reclone did, or got as far as doing (JailDeck #6).
type Reclone struct {
	Root     string   `json:"root"`
	From     string   `json:"from"`
	To       string   `json:"to"`
	OldRoot  string   `json:"old_root"`
	Children []string `json:"children"`
	FailedAt string   `json:"failed_at"`
	Parked   []struct {
		Was string `json:"was"`
		Now string `json:"now"`
	} `json:"parked"`
	Running bool `json:"running"`
}

// Reclone replaces the jail's root with a clone of the template snapshot,
// keeping its child datasets; the jail is stopped for it and started again
// if it was running. A failure after the datasets started moving still
// returns what JailDeck reported, FailedAt and Parked filled in, with the
// error.
func (c *Client) Reclone(ctx context.Context, jail, snapshot string) (Reclone, error) {
	var r Reclone
	status, data, err := c.request(ctx, http.MethodPost,
		"/api/jails/"+url.PathEscape(jail)+"/reclone?confirm="+url.QueryEscape(jail), struct {
			Template string `json:"template"`
		}{snapshot})
	if err != nil {
		return r, err
	}
	if status < 300 {
		return r, json.Unmarshal(data, &r)
	}
	if json.Unmarshal(data, &r) == nil && r.FailedAt != "" {
		return r, &Error{Status: status, Message: "reclone failed at " + r.FailedAt}
	}
	return Reclone{}, responseError(status, data)
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	status, data, err := c.request(ctx, method, path, in)
	if err != nil {
		return err
	}
	if status >= 300 {
		return responseError(status, data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("jaildeck: %s %s: decode: %w", method, path, err)
	}
	return nil
}

func responseError(status int, data []byte) error {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(data, &e)
	if e.Error == "" {
		e.Error = string(bytes.TrimSpace(data[:min(len(data), 200)]))
	}
	return &Error{Status: status, Message: e.Error}
}

// request sends one call and returns its status and body.
func (c *Client) request(ctx context.Context, method, path string, in any) (int, []byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	// The host is ignored: the transport always dials the socket.
	req, err := http.NewRequestWithContext(ctx, method, "http://jaildeck"+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if id, ok := ctx.Value(requestIDKey{}).(string); ok && requestIDPattern.MatchString(id) {
		req.Header.Set("X-Request-Id", id)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("jaildeck: %s %s: %w", method, req.URL.Path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return 0, nil, fmt.Errorf("jaildeck: %s %s: %w", method, req.URL.Path, err)
	}
	return resp.StatusCode, data, nil
}
