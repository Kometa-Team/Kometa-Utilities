// Entrypoint for the transfer container.
//
// It loads the VirusTotal key from a Docker secret, starts transfer.sh on an
// internal address, and serves the configured --listener itself as a reverse
// proxy that:
//
//   - limits uploads (PUT/POST) per client IP over a rolling window. Kometa's
//     Silo poster uploads get their own, larger allowance. transfer.sh's own
//     --rate-limit flag does not enforce anything, so this is the only limit.
//   - deletes a Kometa poster upload shortly after Silo has downloaded it,
//     since that one fetch is all the upload is for.
//
// Configuration (environment):
//
//	UPLOAD_LIMIT         uploads per IP per window (default 5; 0 = unlimited)
//	POSTER_UPLOAD_LIMIT  Kometa poster uploads per IP per window (default 1000; 0 = unlimited)
//	POSTER_MAX_MB        largest upload that counts as a poster, in MB (default 20)
//	UPLOAD_LIMIT_WINDOW  window length as a Go duration (default 24h)
//	POSTER_DELETE_AFTER  delay after Silo's download before the poster is
//	                     deleted, as a Go duration (default 10m; 0 = never)
//	STATE_DIR            where counts and pending deletions are saved (default /ratelimit)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	secretPath   = "/run/secrets/virustotal_key"
	transferBin  = "/go/bin/transfersh"
	internalAddr = "127.0.0.1:8081"
)

var (
	// Kometa names its Silo uploads kometa-poster-<hex>.<image extension>.
	posterName = regexp.MustCompile(`^kometa-poster-[0-9a-f]+\.(?i:jpe?g|png|webp)$`)
	// transfer.sh upload tokens are alphanumeric.
	tokenName = regexp.MustCompile(`^[A-Za-z0-9]+$`)
)

// saveJSON writes v to file atomically.
func saveJSON(file string, v any) {
	b, err := json.Marshal(v)
	if err == nil {
		tmp := file + ".tmp"
		if err = os.WriteFile(tmp, b, 0o600); err == nil {
			err = os.Rename(tmp, file)
		}
	}
	if err != nil {
		logf("cannot save %s: %v", file, err)
	}
}

// loadJSON reads file into v, leaving v unchanged if the file is missing or bad.
func loadJSON(file string, v any) {
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		logf("ignoring unreadable %s: %v", file, err)
	}
}

// limiter counts uploads per client IP over a rolling window and persists the
// counts so a restart does not reset them.
type limiter struct {
	mu     sync.Mutex
	kind   string
	max    int
	window time.Duration
	file   string
	hits   map[string][]time.Time
}

func newLimiter(kind string, max int, window time.Duration, file string) *limiter {
	l := &limiter{kind: kind, max: max, window: window, file: file, hits: map[string][]time.Time{}}
	loadJSON(file, &l.hits)
	if l.hits == nil {
		l.hits = map[string][]time.Time{}
	}
	return l
}

// allow reports whether ip may upload now, and records the upload if so.
// When it may not, retry is how long until its oldest counted upload expires.
func (l *limiter) allow(ip string, now time.Time) (ok bool, retry time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	cutoff := now.Add(-l.window)
	for k, ts := range l.hits {
		i := 0
		for i < len(ts) && !ts[i].After(cutoff) {
			i++
		}
		if i == len(ts) {
			delete(l.hits, k)
		} else if i > 0 {
			l.hits[k] = ts[i:]
		}
	}

	ts := l.hits[ip]
	if len(ts) >= l.max {
		return false, ts[0].Add(l.window).Sub(now)
	}
	l.hits[ip] = append(ts, now)
	saveJSON(l.file, l.hits)
	return true, 0
}

// reaper deletes poster uploads a grace period after Silo has fetched them.
// Pending deletions are saved so a restart does not forget them.
type reaper struct {
	mu      sync.Mutex
	dataDir string
	grace   time.Duration
	file    string
	due     map[string]time.Time // upload token -> when to delete it
}

func newReaper(dataDir string, grace time.Duration, file string) *reaper {
	r := &reaper{dataDir: dataDir, grace: grace, file: file, due: map[string]time.Time{}}
	loadJSON(file, &r.due)
	if r.due == nil {
		r.due = map[string]time.Time{}
	}
	return r
}

// schedule queues the upload holding token/file for deletion. token and file
// have already been checked against tokenName and posterName.
func (r *reaper) schedule(token, file string) {
	if _, err := os.Stat(filepath.Join(r.dataDir, token, file)); err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, queued := r.due[token]; queued {
		return
	}
	r.due[token] = time.Now().Add(r.grace)
	saveJSON(r.file, r.due)
}

// sweep deletes every upload whose grace period has passed.
func (r *reaper) sweep(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	deleted := 0
	for token, at := range r.due {
		if now.Before(at) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(r.dataDir, token)); err != nil {
			logf("cannot delete fetched poster upload %s: %v", token, err)
			continue
		}
		delete(r.due, token)
		deleted++
	}
	if deleted > 0 {
		saveJSON(r.file, r.due)
		logf("deleted %d poster upload(s) fetched by Silo; %d pending", deleted, len(r.due))
	}
}

func (r *reaper) run() {
	for now := range time.Tick(30 * time.Second) {
		r.sweep(now)
	}
}

// posterDownload recognises a download of a Kometa poster upload and returns
// its token and file name. transfer.sh serves downloads at /{token}/{file}
// and at /get/, /inline/ and /download/ variants of that.
func posterDownload(p string) (token, file string, ok bool) {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case len(parts) == 2:
	case len(parts) == 3 && (parts[0] == "get" || parts[0] == "inline" || parts[0] == "download"):
		parts = parts[1:]
	default:
		return "", "", false
	}
	if !tokenName.MatchString(parts[0]) || !posterName.MatchString(parts[1]) {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// recorder notes the status and size of a response as it is written.
type recorder struct {
	http.ResponseWriter
	status  int
	written int64
}

func (rec *recorder) WriteHeader(code int) {
	if rec.status == 0 {
		rec.status = code
	}
	rec.ResponseWriter.WriteHeader(code)
}

func (rec *recorder) Write(b []byte) (int, error) {
	if rec.status == 0 {
		rec.status = http.StatusOK
	}
	n, err := rec.ResponseWriter.Write(b)
	rec.written += int64(n)
	return n, err
}

// Unwrap lets the reverse proxy reach the underlying writer to flush it.
func (rec *recorder) Unwrap() http.ResponseWriter { return rec.ResponseWriter }

// complete reports whether the whole file was sent. httputil.ReverseProxy
// panics (ending the request) if copying the body fails, so reaching this
// point already means the copy finished; the length check is a second guard.
func (rec *recorder) complete() bool {
	if rec.status != http.StatusOK {
		return false
	}
	cl := rec.Header().Get("Content-Length")
	if cl == "" {
		return true
	}
	n, err := strconv.ParseInt(cl, 10, 64)
	return err == nil && n == rec.written
}

// clientIP returns the address the request came from. Behind Caddy, the
// connection comes from a private address and Caddy has set X-Forwarded-For
// to the real client, so the rightmost entry (the one Caddy added) is used.
// Entries further left are client-supplied and are never trusted.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer := net.ParseIP(host)
	if peer == nil || !(peer.IsPrivate() || peer.IsLoopback()) {
		return host
	}
	xff := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
	if xff == "" {
		return host
	}
	parts := strings.Split(xff, ",")
	last := strings.TrimSpace(parts[len(parts)-1])
	if ip := net.ParseIP(last); ip != nil {
		return ip.String()
	}
	return host
}

type config struct {
	uploads, posters *limiter // nil when unlimited
	posterMaxBytes   int64
	reaper           *reaper // nil when posters are never deleted
}

func newHandler(cfg config) http.Handler {
	target := &url.URL{Scheme: "http", Host: internalAddr}
	proxy := &httputil.ReverseProxy{
		// Rewrite (unlike Director) does not append to X-Forwarded-For, so
		// transfer.sh sees exactly the forwarding headers Caddy sent it.
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v, ok := pr.In.Header[h]; ok {
					pr.Out.Header[h] = v
				}
			}
		},
		FlushInterval: -1,
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut, http.MethodPost:
			l := cfg.uploads
			if r.Method == http.MethodPut && posterName.MatchString(path.Base(r.URL.Path)) &&
				r.ContentLength > 0 && r.ContentLength <= cfg.posterMaxBytes {
				l = cfg.posters
			}
			if l == nil {
				break
			}
			ip := clientIP(r)
			if ok, retry := l.allow(ip, time.Now()); !ok {
				secs := int(retry.Seconds()) + 1
				logf("%s limit reached for %s (%s %s), retry in %ds", l.kind, ip, r.Method, r.URL.Path, secs)
				w.Header().Set("Retry-After", strconv.Itoa(secs))
				http.Error(w, fmt.Sprintf("Upload limit reached: %d %s per %s per IP address. Try again in %s.",
					l.max, l.kind, l.window, retry.Round(time.Second)), http.StatusTooManyRequests)
				return
			}

		case http.MethodGet:
			if cfg.reaper == nil || !strings.HasPrefix(r.UserAgent(), "Silo/") || r.Header.Get("Range") != "" {
				break
			}
			if token, file, ok := posterDownload(r.URL.Path); ok {
				rec := &recorder{ResponseWriter: w}
				proxy.ServeHTTP(rec, r)
				if rec.complete() {
					cfg.reaper.schedule(token, file)
				}
				return
			}
		}
		proxy.ServeHTTP(w, r)
	})
}

// splitArgs takes transfer.sh's arguments, removes its --listener (which this
// process serves instead), points transfer.sh at internalAddr, and reports
// the --basedir uploads are stored in.
func splitArgs(args []string) (public, baseDir string, child []string) {
	public, baseDir = ":8080", "/data"
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--listener" && i+1 < len(args):
			public = args[i+1]
			i++
		case strings.HasPrefix(a, "--listener="):
			public = strings.TrimPrefix(a, "--listener=")
		default:
			if a == "--basedir" && i+1 < len(args) {
				baseDir = args[i+1]
			} else if strings.HasPrefix(a, "--basedir=") {
				baseDir = strings.TrimPrefix(a, "--basedir=")
			}
			child = append(child, a)
		}
	}
	return public, baseDir, append(child, "--listener", internalAddr)
}

func envInt(name string, def int) (int, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a whole number, got %q", name, v)
	}
	return n, nil
}

func envDuration(name string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%s must be a duration such as 24h or 10m, got %q", name, v)
	}
	return d, nil
}

func configFromEnv(baseDir string) (config, error) {
	var cfg config
	uploads, err := envInt("UPLOAD_LIMIT", 5)
	if err != nil {
		return cfg, err
	}
	posters, err := envInt("POSTER_UPLOAD_LIMIT", 1000)
	if err != nil {
		return cfg, err
	}
	posterMB, err := envInt("POSTER_MAX_MB", 20)
	if err != nil {
		return cfg, err
	}
	window, err := envDuration("UPLOAD_LIMIT_WINDOW", 24*time.Hour)
	if err != nil {
		return cfg, err
	}
	if window == 0 {
		return cfg, errors.New("UPLOAD_LIMIT_WINDOW must be more than zero")
	}
	grace, err := envDuration("POSTER_DELETE_AFTER", 10*time.Minute)
	if err != nil {
		return cfg, err
	}
	dir := os.Getenv("STATE_DIR")
	if dir == "" {
		dir = "/ratelimit"
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return cfg, fmt.Errorf("create state directory: %w", err)
	}

	cfg.posterMaxBytes = int64(posterMB) << 20
	if uploads > 0 {
		cfg.uploads = newLimiter("uploads", uploads, window, filepath.Join(dir, "state.json"))
		logf("allowing %d uploads per %s per IP", uploads, window)
	} else {
		logf("general uploads unlimited (UPLOAD_LIMIT=0)")
	}
	if posters > 0 {
		cfg.posters = newLimiter("poster uploads", posters, window, filepath.Join(dir, "posters.json"))
		logf("allowing %d Kometa poster uploads (up to %d MB) per %s per IP", posters, posterMB, window)
	} else {
		logf("Kometa poster uploads (up to %d MB) unlimited (POSTER_UPLOAD_LIMIT=0)", posterMB)
	}
	if grace > 0 {
		cfg.reaper = newReaper(baseDir, grace, filepath.Join(dir, "pending-deletes.json"))
		logf("deleting Kometa posters %s after Silo fetches them (%d pending)", grace, len(cfg.reaper.due))
	} else {
		logf("not deleting fetched posters (POSTER_DELETE_AFTER=0)")
	}
	return cfg, nil
}

func logf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "[transfer-guard] "+format+"\n", a...)
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	os.Exit(1)
}

func main() {
	secret, err := os.ReadFile(secretPath)
	if err != nil {
		fatal("read VirusTotal secret: %v", err)
	}
	key := strings.TrimSpace(string(secret))
	if key == "" {
		fatal("VirusTotal secret is empty")
	}
	if err := os.Setenv("VIRUSTOTAL_KEY", key); err != nil {
		fatal("set VirusTotal environment: %v", err)
	}

	public, baseDir, childArgs := splitArgs(os.Args[1:])
	cfg, err := configFromEnv(baseDir)
	if err != nil {
		fatal("transfer guard: %v", err)
	}
	if cfg.reaper != nil {
		go cfg.reaper.run()
	}

	cmd := exec.Command(transferBin, childArgs...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		fatal("start transfer.sh: %v", err)
	}

	srv := &http.Server{Addr: public, Handler: newHandler(cfg), ReadHeaderTimeout: 30 * time.Second}

	var stopping sync.Once
	stop := func(sig os.Signal) {
		stopping.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
			_ = cmd.Process.Signal(sig)
		})
	}

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	go func() { stop(<-sigs) }()

	var listenFailed atomic.Bool
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "listen on %s: %v\n", public, err)
			listenFailed.Store(true)
			stop(syscall.SIGTERM)
		}
	}()

	_ = cmd.Wait()
	code := cmd.ProcessState.ExitCode()
	if listenFailed.Load() || code < 0 {
		code = 1
	}
	os.Exit(code)
}
