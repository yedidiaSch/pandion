// SPDX-License-Identifier: AGPL-3.0-or-later

// Package lambda implements provider.Provider + provider.GPUProvider +
// provider.Pricer for Lambda Cloud (https://cloud.lambdalabs.com) — a Tier-A GPU
// cloud (see docs/gpu-design.md §5): full VMs whose base image (Lambda Stack) is
// already CUDA-native, so Pandion's kernel-space overlay + eBPF/XDP lockdown work
// unchanged and no driver injection is needed.
//
// Two Lambda-specific shapes drive the design:
//   - Lambda has NO server labels/tags. Cluster membership (C4 reconcile) is
//     encoded in the instance NAME ("pandion-<cluster>--<node>") and recovered by
//     splitting on the "--" delimiter, since both halves are hyphen-sanitized.
//   - Lambda only offers GPU instances and the OS image is fixed (Lambda Stack),
//     so CreateServer requires a GPU request and ignores spec.Image.
package lambda

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yedidiaSch/pandion/internal/provider"
)

// defaultBaseURL is the Lambda Cloud API v1 root. Overridable in tests.
const defaultBaseURL = "https://cloud.lambdalabs.com/api/v1"

var nonDNS = regexp.MustCompile(`[^a-z0-9]+`)

// namePrefix tags every Pandion instance (there are no labels to select on).
const namePrefix = "pandion"

// nameSep separates the cluster id from the node in an instance name. Both halves
// are sanitized so no other "--" can appear, making the split unambiguous.
const nameSep = "--"

// serverName encodes cluster membership into the instance name, since Lambda has
// no labels. sanitize collapses any run of non-[a-z0-9] to a single "-", so the
// only "--" in the result is nameSep.
func serverName(clusterID, node string) string {
	return fmt.Sprintf("%s-%s%s%s", namePrefix, sanitize(clusterID), nameSep, sanitize(node))
}

// clusterOf recovers the cluster id from an instance name, or "" if the name is
// not a Pandion-managed instance.
func clusterOf(name string) string {
	rest, ok := strings.CutPrefix(name, namePrefix+"-")
	if !ok {
		return ""
	}
	cid, _, ok := strings.Cut(rest, nameSep)
	if !ok {
		return ""
	}
	return cid
}

// sanitize lowercases and reduces to [a-z0-9-] with single hyphens, no edges.
func sanitize(s string) string {
	s = nonDNS.ReplaceAllString(strings.ToLower(s), "-")
	return strings.Trim(s, "-")
}

// Lambda is a provider.Provider backed by Lambda Cloud.
type Lambda struct {
	apiKey     string
	baseURL    string
	http       *http.Client
	regionPref []string

	// Lambda's API is fronted by Cloudflare, which answers request bursts with
	// 429 (code 1015 — a time-windowed rate limit, not a ban). Two defenses,
	// both centralized in do() so every call site inherits them:
	//   - minGap enforces a minimum spacing between outbound requests so
	//     concurrent node polls / rapid list calls don't trip the limit.
	//   - do() retries 429 (and transient 5xx) with backoff to ride out a
	//     throttle that slips through.
	mu          sync.Mutex
	lastReq     time.Time
	minGap      time.Duration
	maxRetry    int
	backoffBase time.Duration
	backoffMax  time.Duration
}

// Option configures a Lambda provider.
type Option func(*Lambda)

// WithBaseURL overrides the API root (tests point this at an httptest server).
func WithBaseURL(u string) Option { return func(l *Lambda) { l.baseURL = strings.TrimRight(u, "/") } }

// WithHTTPClient overrides the HTTP client (tests inject a stub transport).
func WithHTTPClient(c *http.Client) Option { return func(l *Lambda) { l.http = c } }

// WithMinGap sets the minimum spacing between outbound API requests (rate-limit
// defense). Tests pass 0 to run without throttling.
func WithMinGap(d time.Duration) Option { return func(l *Lambda) { l.minGap = d } }

// WithRegionPref sets preferred regions, in priority order.
func WithRegionPref(regions ...string) Option {
	return func(l *Lambda) {
		if len(regions) > 0 {
			l.regionPref = regions
		}
	}
}

// New returns a Lambda provider. apiKey is a Lambda Cloud API key (Basic auth,
// key as the username).
func New(apiKey string, opts ...Option) *Lambda {
	l := &Lambda{
		apiKey:      apiKey,
		baseURL:     defaultBaseURL,
		http:        &http.Client{Timeout: 30 * time.Second},
		minGap:      300 * time.Millisecond,
		maxRetry:    5,
		backoffBase: time.Second,
		backoffMax:  8 * time.Second,
	}
	for _, o := range opts {
		o(l)
	}
	return l
}

// Name implements provider.Provider.
func (l *Lambda) Name() string { return "lambda" }

// CreateServer launches a GPU instance. Lambda is GPU-only: the request must
// carry a GPU (or an exact type). The CUDA-native image is inherent (Lambda
// Stack); a custom image (spec.Image) is refused rather than silently ignored.
// spec.UserData is passed as cloud-init.
func (l *Lambda) CreateServer(ctx context.Context, spec provider.ServerSpec) (provider.Server, error) {
	if img := strings.TrimSpace(spec.Image); img != "" {
		return provider.Server{}, fmt.Errorf("lambda: custom images are not supported (got image %q); instances boot Lambda Stack — install extra software with --setup", img)
	}
	if !spec.GPU.Wanted() && spec.Type == "" {
		return provider.Server{}, fmt.Errorf("lambda only provisions GPU instances — pass --gpu MODEL (see `pandion list-gpus --provider lambda`)")
	}

	// resolve the (type, region) to launch: an explicit --size wins, else discover
	// the cheapest available SKU satisfying the GPU request.
	typeName, region := spec.Type, ""
	if typeName == "" {
		var err error
		typeName, region, err = l.ResolveGPUType(ctx, spec.GPU, spec.RegionPref)
		if err != nil {
			return provider.Server{}, err
		}
	} else {
		off, err := l.offeringFor(ctx, typeName)
		if err != nil {
			return provider.Server{}, err
		}
		region = pickRegion(off.Regions, spec.RegionPref)
		if region == "" {
			return provider.Server{}, fmt.Errorf("lambda: type %q has no region with capacity", typeName)
		}
	}

	// ensure a registered SSH key holds the login public key (launch needs a name).
	keyNames, err := l.ensureLoginKey(ctx, spec.ClusterID, spec.LoginPubKey)
	if err != nil {
		return provider.Server{}, err
	}

	body := launchReq{
		RegionName:       region,
		InstanceTypeName: typeName,
		SSHKeyNames:      keyNames,
		Name:             serverName(spec.ClusterID, spec.Name),
		Quantity:         1,
		UserData:         spec.UserData,
	}
	var lr struct {
		Data struct {
			InstanceIDs []string `json:"instance_ids"`
		} `json:"data"`
	}
	if err := l.do(ctx, http.MethodPost, "/instance-operations/launch", body, &lr); err != nil {
		return provider.Server{}, fmt.Errorf("launch: %w", err)
	}
	if len(lr.Data.InstanceIDs) == 0 {
		return provider.Server{}, fmt.Errorf("lambda: launch returned no instance id")
	}
	id := lr.Data.InstanceIDs[0]
	srv, err := l.waitRunning(ctx, id, spec.ClusterID, spec.Progress)
	if err != nil && !provider.IsTransientProvision(err) {
		// The launch was ACCEPTED: the instance exists (and may bill) even though it
		// never became usable — typically a boot that outlived the deadline. Say so,
		// and hand the id back so the caller can destroy it rather than orphan it.
		return provider.Server{}, &provider.LaunchedError{
			ServerID: id,
			Err:      fmt.Errorf("lambda instance %s was launched but never became ready: %w", id, err),
		}
	}
	return srv, err
}

// progressEvery is how often waitRunning repeats an unchanged status, so a long
// boot still shows signs of life. A var so tests can shorten it.
var progressEvery = time.Minute

// pollEvery is the instance status poll interval. A var so tests can shorten it.
var pollEvery = 5 * time.Second

// waitRunning polls until the instance is active with an IP, then returns it.
// Lambda boots take 2–15 minutes, so every status change (and a periodic
// heartbeat) is reported through progress — otherwise `up` looks hung.
func (l *Lambda) waitRunning(ctx context.Context, id, clusterID string, progress provider.ProgressFunc) (provider.Server, error) {
	start := time.Now()
	lastStatus, lastReport := "", time.Time{}
	for {
		inst, err := l.getInstance(ctx, id)
		if err != nil {
			return provider.Server{}, err
		}
		if progress != nil {
			st := strings.ToLower(strings.TrimSpace(inst.Status))
			if st != lastStatus || time.Since(lastReport) >= progressEvery {
				progress(fmt.Sprintf("lambda instance %s: %s (%s elapsed)", shortID(id), dashIfEmpty(st), time.Since(start).Round(time.Second)))
				lastStatus, lastReport = st, time.Now()
			}
		}
		if strings.EqualFold(inst.Status, "active") && inst.IP != "" {
			return toServer(inst, clusterID), nil
		}
		if isGone(inst.Status) || strings.EqualFold(inst.Status, "error") {
			// Lambda killed the VM during boot (capacity/spot). Best-effort clean up
			// the dead instance, then signal a TRANSIENT failure so the orchestrator
			// relaunches a fresh one instead of failing the whole up.
			_ = l.DestroyServer(ctx, id)
			return provider.Server{}, &provider.TransientProvisionError{
				Err: fmt.Errorf("lambda: instance %s entered status %q while booting", id, inst.Status),
			}
		}
		select {
		case <-ctx.Done():
			return provider.Server{}, ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// shortID trims a 32-hex Lambda instance id for progress lines.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// DestroyServer terminates an instance by id. Idempotent: an already-absent
// instance is success (Lambda returns the id in "terminated_instances" or a
// not-found error, both treated as gone).
func (l *Lambda) DestroyServer(ctx context.Context, id string) error {
	err := l.do(ctx, http.MethodPost, "/instance-operations/terminate",
		terminateReq{InstanceIDs: []string{id}}, nil)
	if err != nil && isNotFound(err) {
		return nil
	}
	return err
}

// ListByTag returns all instances for a cluster — the reconcile source of truth
// (C4). Lambda has no labels, so it filters live instances by the name prefix.
func (l *Lambda) ListByTag(ctx context.Context, clusterID string) ([]provider.Server, error) {
	insts, err := l.listInstances(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]provider.Server, 0, len(insts))
	for _, in := range insts {
		if clusterOf(in.Name) == sanitize(clusterID) {
			out = append(out, toServer(in, clusterID))
		}
	}
	return out, nil
}

// ListAllTagged returns every Pandion-managed instance (any cluster) — the
// reaper's source of truth. Selects on the name prefix.
func (l *Lambda) ListAllTagged(ctx context.Context) ([]provider.Server, error) {
	insts, err := l.listInstances(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]provider.Server, 0, len(insts))
	for _, in := range insts {
		if cid := clusterOf(in.Name); cid != "" {
			out = append(out, toServer(in, cid))
		}
	}
	return out, nil
}

// toServer maps a Lambda instance to a provider.Server, deriving the GPU from the
// instance type name/description.
//
// Lambda reports no creation/launch timestamp — only first_healthy (null until
// the VM first passes health checks). It is used as Created: a LOWER bound on
// the instance's age (billing starts at launch, earlier). Callers combine it with
// Pandion's own journaled launch time; a never-healthy instance has a zero
// Created, i.e. "unknown".
func toServer(in instance, clusterID string) provider.Server {
	gpu, _ := parseGPU(in.InstanceType.Name, in.InstanceType.Description)
	s := provider.Server{
		ID:        in.ID,
		Name:      in.Name,
		ClusterID: clusterID,
		Type:      in.InstanceType.Name,
		Region:    in.Region.Name,
		IP:        in.IP,
		GPU:       gpu,
		Status:    serverStatus(in.Status),
	}
	if in.FirstHealthy != nil {
		if t, err := time.Parse(time.RFC3339, *in.FirstHealthy); err == nil {
			s.Created = t
		}
	}
	return s
}

// serverStatus maps a Lambda status onto provider.Server.Status ("" = running).
func serverStatus(st string) string {
	switch st = strings.ToLower(strings.TrimSpace(st)); st {
	case "active", "":
		return ""
	case "terminating":
		return provider.StatusTerminating
	default:
		return st // booting, unhealthy, ...
	}
}

// pickRegion returns the first preferred region present in avail, else the first
// available region.
func pickRegion(avail, pref []string) string {
	for _, p := range pref {
		for _, a := range avail {
			if a == p {
				return a
			}
		}
	}
	if len(avail) > 0 {
		return avail[0]
	}
	return ""
}

// --- low-level API ---------------------------------------------------------

type launchReq struct {
	RegionName       string   `json:"region_name"`
	InstanceTypeName string   `json:"instance_type_name"`
	SSHKeyNames      []string `json:"ssh_key_names"`
	Name             string   `json:"name,omitempty"`
	Quantity         int      `json:"quantity,omitempty"`
	UserData         string   `json:"user_data,omitempty"`
}

type terminateReq struct {
	InstanceIDs []string `json:"instance_ids"`
}

// instance is a Lambda instance as returned by GET /instances[/{id}].
type instance struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	IP           string `json:"ip"`
	Status       string `json:"status"`
	Region       region `json:"region"`
	InstanceType itype  `json:"instance_type"`
	// FirstHealthy is when the instance first passed health checks (RFC3339), or
	// null if it never has — Lambda's only timestamp on an instance.
	FirstHealthy *string `json:"first_healthy"`
}

type region struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type itype struct {
	Name            string `json:"name"`
	Description     string `json:"description"`
	PriceCentsPerHr int    `json:"price_cents_per_hour"`
	Specs           specs  `json:"specs"`
}

type specs struct {
	VCPUs     int `json:"vcpus"`
	MemoryGiB int `json:"memory_gib"`
	GPUs      int `json:"gpus"`
}

func (l *Lambda) getInstance(ctx context.Context, id string) (instance, error) {
	var r struct {
		Data instance `json:"data"`
	}
	if err := l.do(ctx, http.MethodGet, "/instances/"+id, nil, &r); err != nil {
		return instance{}, err
	}
	return r.Data, nil
}

func (l *Lambda) listInstances(ctx context.Context) ([]instance, error) {
	var r struct {
		Data []instance `json:"data"`
	}
	if err := l.do(ctx, http.MethodGet, "/instances", nil, &r); err != nil {
		return nil, err
	}
	// Lambda termination is ASYNC: after DestroyServer the API keeps returning the
	// instance as "terminating" — usually ~30s, but an instance that never finished
	// launching has been seen stuck there for 20+ minutes. A terminating instance
	// is NOT gone (it may still bill), so it is kept, tagged
	// provider.StatusTerminating: `down` waits for it and `ls` shows it. Only
	// terminal states ("terminated", "preempted") are dropped.
	out := r.Data[:0]
	for _, in := range r.Data {
		if isGone(in.Status) {
			continue
		}
		out = append(out, in)
	}
	return out, nil
}

// isGone reports whether a Lambda instance status is terminal — the instance no
// longer exists for reconciliation (and no longer bills).
func isGone(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "terminated", "preempted":
		return true
	}
	return false
}

// apiError is a non-2xx Lambda API error body.
type apiError struct {
	Status int
	Code   string
	Msg    string
}

func (e *apiError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("lambda api %d (%s): %s", e.Status, e.Code, e.Msg)
	}
	return fmt.Sprintf("lambda api %d: %s", e.Status, e.Msg)
}

func isNotFound(err error) bool {
	var ae *apiError
	if e, ok := err.(*apiError); ok {
		ae = e
	}
	if ae == nil {
		return false
	}
	return ae.Status == http.StatusNotFound || strings.Contains(ae.Code, "not-found")
}

// do performs an authenticated JSON request, throttled and retried. It enforces
// the minimum inter-request gap, then retries on a rate-limit (429) or transient
// 5xx with exponential backoff (honoring Retry-After), up to maxRetry attempts.
// Non-retryable errors (4xx other than 429) return immediately.
func (l *Lambda) do(ctx context.Context, method, path string, body, out any) error {
	for attempt := 0; ; attempt++ {
		if err := l.throttle(ctx); err != nil {
			return err
		}
		err, retryAfter := l.doOnce(ctx, method, path, body, out)
		if err == nil {
			return nil
		}
		if !retryable(err) || attempt >= l.maxRetry {
			return err
		}
		wait := l.backoffDelay(attempt, retryAfter)
		fmt.Fprintf(errWriter, "lambda: rate-limited by provider, retrying in %s (attempt %d/%d)\n",
			wait.Round(time.Millisecond), attempt+1, l.maxRetry)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// errWriter is where retry notices go (stderr, so a waiting client sees progress
// rather than a silent hang; never stdout, so --json output stays clean).
// Overridable in tests.
var errWriter io.Writer = os.Stderr

// throttle blocks until at least minGap has elapsed since the previous request,
// reserving this request's slot so concurrent callers queue rather than burst.
func (l *Lambda) throttle(ctx context.Context) error {
	if l.minGap <= 0 {
		return nil
	}
	l.mu.Lock()
	now := time.Now()
	wait := max(l.minGap-now.Sub(l.lastReq), 0)
	l.lastReq = now.Add(wait)
	l.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return nil
	}
}

// doOnce performs a single authenticated JSON request. Auth is HTTP Basic with
// the API key as the username (Lambda's documented scheme). It returns the
// error (if any) and the parsed Retry-After delay (0 if absent).
func (l *Lambda) doOnce(ctx context.Context, method, path string, body, out any) (error, time.Duration) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err, 0
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, l.baseURL+path, rdr)
	if err != nil {
		return err, 0
	}
	req.SetBasicAuth(l.apiKey, "")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := l.http.Do(req)
	if err != nil {
		return err, 0
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		ae := &apiError{Status: resp.StatusCode, Msg: strings.TrimSpace(string(data))}
		var body struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &body) == nil && body.Error.Message != "" {
			ae.Code, ae.Msg = body.Error.Code, body.Error.Message
		}
		return ae, parseRetryAfter(resp.Header.Get("Retry-After"))
	}
	if out != nil {
		return json.Unmarshal(data, out), 0
	}
	return nil, 0
}

// retryable reports whether an API error is worth retrying: a 429 rate-limit or
// a transient 5xx. A 429 means the request was rejected (not processed), so even
// a launch is safe to retry — no instance was created.
func retryable(err error) bool {
	var ae *apiError
	if e, ok := err.(*apiError); ok {
		ae = e
	}
	if ae == nil {
		return false
	}
	return ae.Status == http.StatusTooManyRequests || ae.Status >= 500
}

// backoffDelay returns the wait before the next attempt: exponential backoff
// (base, 2×base, 4×base, … capped at backoffMax) with jitter to desynchronize
// concurrent node polls. The server's Retry-After is honored only as a floor —
// when it asks for *longer* — so a Retry-After of 0 (which Cloudflare's 1015
// sends) can never make us retry faster than real backoff and re-trip the limit.
func (l *Lambda) backoffDelay(attempt int, retryAfter time.Duration) time.Duration {
	d := min(l.backoffBase<<attempt, l.backoffMax)
	d += time.Duration(rand.Int63n(int64(d/2) + 1))
	return max(d, retryAfter)
}

// parseRetryAfter parses a Retry-After header value (delta-seconds only; Lambda/
// Cloudflare use the numeric form). Returns 0 if empty or unparseable.
func parseRetryAfter(v string) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	return 0
}

var _ provider.Provider = (*Lambda)(nil)
var _ provider.GPUProvider = (*Lambda)(nil)
var _ provider.Pricer = (*Lambda)(nil)
