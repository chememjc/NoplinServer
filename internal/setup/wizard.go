package setup

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/db"
)

// Wizard is the first-run setup HTTP handler. It is served alone (no app, no
// API) until an operator configures and creates a database, at which point Done
// fires and the boot flow proceeds with the persisted connection.
type Wizard struct {
	cfg      config.Config
	key      []byte
	log      *slog.Logger
	tmpl     *template.Template
	token    string // one-time setup token; every /setup* request must present it
	done     chan struct{}
	doneOnce sync.Once
	mu       sync.Mutex
	result   Bootstrap
}

// NewWizard builds a wizard for cfg. key encrypts the bootstrap file.
func NewWizard(cfg config.Config, key []byte, log *slog.Logger) *Wizard {
	return &Wizard{
		cfg:  cfg,
		key:  key,
		log:  log,
		tmpl: template.Must(template.New("setup").Parse(wizardHTML)),
		done: make(chan struct{}),
	}
}

// ArmToken generates the one-time setup token, persists it (0600) to
// cfg.SetupTokenPath(), and returns it so the boot flow can log it prominently.
// Once armed, every /setup* request must present the token (query param on GET,
// form field on POST). The file is removed when the wizard completes.
func (wz *Wizard) ArmToken() (string, error) {
	buf := make([]byte, 16) // 128-bit
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := hex.EncodeToString(buf)
	path := wz.cfg.SetupTokenPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		return "", err
	}
	wz.token = token
	return token, nil
}

// Done is closed once setup completes; the boot flow waits on it.
func (wz *Wizard) Done() <-chan struct{} { return wz.done }

// Result returns the chosen bootstrap after Done fires.
func (wz *Wizard) Result() Bootstrap {
	wz.mu.Lock()
	defer wz.mu.Unlock()
	return wz.result
}

// Handler returns the wizard's routes. Every /setup* handler is wrapped by
// requireToken so the first-run wizard is not reachable by an unauthenticated
// visitor on the public listener (only an operator with log/filesystem access
// sees the token).
func (wz *Wizard) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /setup", wz.requireToken(wz.form))
	mux.HandleFunc("POST /setup/test", wz.requireToken(wz.test))
	mux.HandleFunc("POST /setup/create", wz.requireToken(wz.create))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
	})
	return mux
}

// requireToken enforces the one-time setup token on a /setup* handler: a query
// param on GET, a form field on POST, constant-time compared against the armed
// token. Requests without the correct token get 403.
func (wz *Wizard) requireToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var got string
		if r.Method == http.MethodGet {
			got = r.URL.Query().Get("token")
		} else {
			_ = r.ParseForm()
			got = r.PostFormValue("token")
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(wz.token)) != 1 {
			http.Error(w, "forbidden: a valid setup token is required (see the server log)", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func (wz *Wizard) form(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = wz.tmpl.Execute(w, map[string]any{"Driver": wz.cfg.DB.Driver, "Message": "", "Token": wz.token})
}

// bootstrapFromForm reads the driver/dsn/max_conns fields.
func (wz *Wizard) bootstrapFromForm(r *http.Request) Bootstrap {
	_ = r.ParseForm()
	b := Bootstrap{
		Driver: r.PostFormValue("driver"),
		DSN:    r.PostFormValue("dsn"),
	}
	fmt.Sscanf(r.PostFormValue("max_conns"), "%d", &b.MaxConns)
	if b.MaxConns <= 0 {
		b.MaxConns = 20
	}
	return b
}

// testConnection opens the target database, which pings it, and reports the
// round-trip latency. It does NOT migrate or write anything.
func (wz *Wizard) testConnection(b Bootstrap) (time.Duration, error) {
	cfg := Apply(wz.cfg, b)
	start := time.Now()
	d, err := db.Open(cfg)
	if err != nil {
		return 0, err
	}
	d.Close()
	return time.Since(start), nil
}

func (wz *Wizard) test(w http.ResponseWriter, r *http.Request) {
	b := wz.bootstrapFromForm(r)
	if err := checkDSNHost(b.DSN); err != nil {
		wz.fail(w, b, "Connection rejected: "+err.Error())
		return
	}
	lat, err := wz.testConnection(b)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err != nil {
		w.WriteHeader(http.StatusOK)
		_ = wz.tmpl.Execute(w, map[string]any{"Driver": b.Driver, "Message": "Connection failed: " + err.Error(), "Token": wz.token})
		return
	}
	_ = wz.tmpl.Execute(w, map[string]any{"Driver": b.Driver,
		"Message": fmt.Sprintf("Connection OK (%s). You can now create the schema.", lat.Round(time.Millisecond)),
		"Token":   wz.token})
}

func (wz *Wizard) create(w http.ResponseWriter, r *http.Request) {
	b := wz.bootstrapFromForm(r)
	if err := checkDSNHost(b.DSN); err != nil {
		wz.fail(w, b, "Connection rejected: "+err.Error())
		return
	}
	cfg := Apply(wz.cfg, b)
	d, err := db.Open(cfg)
	if err != nil {
		wz.fail(w, b, "Connection failed: "+err.Error())
		return
	}
	if err := d.Migrate(context.Background()); err != nil {
		d.Close()
		wz.fail(w, b, "Migration failed: "+err.Error())
		return
	}
	d.Close()
	if err := Save(wz.cfg.BootstrapPath(), wz.key, b); err != nil {
		wz.fail(w, b, "Could not persist configuration: "+err.Error())
		return
	}
	wz.mu.Lock()
	wz.result = b
	wz.mu.Unlock()
	// Setup succeeded: the one-time token has served its purpose, so remove it.
	_ = os.Remove(wz.cfg.SetupTokenPath())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(doneHTML))
	// Signal the boot flow to continue with the configured database.
	wz.doneOnce.Do(func() { close(wz.done) })
}

func (wz *Wizard) fail(w http.ResponseWriter, b Bootstrap, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = wz.tmpl.Execute(w, map[string]any{"Driver": b.Driver, "Message": msg, "Token": wz.token})
}

// checkDSNHost is an SSRF guard for the wizard's connection target. The wizard
// runs unauthenticated on the public listener during first-run, so without this
// a caller could use /setup/test as a port scanner or cloud-metadata probe by
// pointing arbitrary DSNs at internal addresses.
//
// Trade-off: a local database (Postgres/MySQL on the same host) is a common
// first-run case, so loopback (127.0.0.0/8, ::1, "localhost") is explicitly
// ALLOWED. Any host that resolves into a private, link-local, or unspecified
// range — 10/8, 172.16/12, 192.168/16, 169.254/16 (incl. the 169.254.169.254
// metadata endpoint), 0.0.0.0, etc. — is REJECTED. Public addresses are allowed
// (a remote managed database is legitimate); an unresolvable host is left for
// db.Open to fail on, since no internal host is reached.
func checkDSNHost(dsn string) error {
	for _, host := range dsnHosts(dsn) {
		if err := checkHost(host); err != nil {
			return err
		}
	}
	return nil
}

func checkHost(host string) error {
	if host == "" || strings.EqualFold(host, "localhost") {
		return nil
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		resolved, err := net.LookupIP(host)
		if err != nil {
			return nil // unresolvable: db.Open will fail; nothing internal reached.
		}
		ips = resolved
	}
	for _, ip := range ips {
		if ip.IsLoopback() {
			continue
		}
		if ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			return fmt.Errorf("host %q resolves to a disallowed internal address (%s)", host, ip)
		}
	}
	return nil
}

// dsnHosts extracts candidate network hosts from a database DSN. It handles the
// URL form (postgres://user:pass@host:port/db), the Go MySQL form
// (user:pass@tcp(host:port)/db) and the libpq keyword form (host=...). It
// returns nil for SQLite or hostless DSNs.
var mysqlHostRe = regexp.MustCompile(`@tcp\(([^)]+)\)`)
var pgKeywordHostRe = regexp.MustCompile(`(?:^|\s)host=(\S+)`)

func dsnHosts(dsn string) []string {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return nil
	}
	var hosts []string
	if u, err := url.Parse(dsn); err == nil && u.Host != "" {
		hosts = append(hosts, u.Hostname())
	}
	for _, m := range mysqlHostRe.FindAllStringSubmatch(dsn, -1) {
		if h, _, err := net.SplitHostPort(m[1]); err == nil {
			hosts = append(hosts, h)
		} else {
			hosts = append(hosts, m[1])
		}
	}
	for _, m := range pgKeywordHostRe.FindAllStringSubmatch(dsn, -1) {
		hosts = append(hosts, m[1])
	}
	return hosts
}

const wizardHTML = `<!doctype html>
<html><head><meta charset="utf-8"><title>Noplin Setup</title>
<style>body{font-family:system-ui,sans-serif;max-width:40rem;margin:3rem auto;padding:0 1rem}
label{display:block;margin:.75rem 0 .25rem}input,select{width:100%;padding:.5rem;box-sizing:border-box}
.msg{margin:1rem 0;padding:.75rem;background:#eef;border:1px solid #99c}
button{margin-top:1rem;padding:.6rem 1rem}</style></head>
<body>
<h1>Noplin Server setup</h1>
<p>No database is configured yet. Choose a backend, test the connection, then create the schema.</p>
{{if .Message}}<div class="msg">{{.Message}}</div>{{end}}
<form method="post">
<input type="hidden" name="token" value="{{.Token}}">
<label>Backend</label>
<select name="driver">
<option value="sqlite"{{if eq .Driver "sqlite"}} selected{{end}}>SQLite (embedded)</option>
<option value="postgres"{{if eq .Driver "postgres"}} selected{{end}}>PostgreSQL</option>
<option value="mysql"{{if eq .Driver "mysql"}} selected{{end}}>MySQL / MariaDB</option>
</select>
<label>Connection string (DSN) &mdash; leave blank for SQLite</label>
<input name="dsn" placeholder="postgres://user:pass@host:5432/db?sslmode=disable">
<label>Max connections</label>
<input name="max_conns" value="20">
<button formaction="/setup/test">Test connection</button>
<button formaction="/setup/create">Create schema &amp; finish</button>
</form>
</body></html>`

const doneHTML = `<!doctype html>
<html><head><meta charset="utf-8"><title>Noplin Setup complete</title>
<style>body{font-family:system-ui,sans-serif;max-width:40rem;margin:3rem auto;padding:0 1rem}</style></head>
<body><h1>Setup complete</h1>
<p>The database is configured and migrated. Noplin is starting up &mdash; reload this page in a few seconds.</p>
</body></html>`
