package setup

import (
	"context"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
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

// Done is closed once setup completes; the boot flow waits on it.
func (wz *Wizard) Done() <-chan struct{} { return wz.done }

// Result returns the chosen bootstrap after Done fires.
func (wz *Wizard) Result() Bootstrap {
	wz.mu.Lock()
	defer wz.mu.Unlock()
	return wz.result
}

// Handler returns the wizard's routes.
func (wz *Wizard) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /setup", wz.form)
	mux.HandleFunc("POST /setup/test", wz.test)
	mux.HandleFunc("POST /setup/create", wz.create)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
	})
	return mux
}

func (wz *Wizard) form(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = wz.tmpl.Execute(w, map[string]any{"Driver": wz.cfg.DB.Driver, "Message": ""})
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
	lat, err := wz.testConnection(b)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err != nil {
		w.WriteHeader(http.StatusOK)
		_ = wz.tmpl.Execute(w, map[string]any{"Driver": b.Driver, "Message": "Connection failed: " + err.Error()})
		return
	}
	_ = wz.tmpl.Execute(w, map[string]any{"Driver": b.Driver,
		"Message": fmt.Sprintf("Connection OK (%s). You can now create the schema.", lat.Round(time.Millisecond))})
}

func (wz *Wizard) create(w http.ResponseWriter, r *http.Request) {
	b := wz.bootstrapFromForm(r)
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
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(doneHTML))
	// Signal the boot flow to continue with the configured database.
	wz.doneOnce.Do(func() { close(wz.done) })
}

func (wz *Wizard) fail(w http.ResponseWriter, b Bootstrap, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = wz.tmpl.Execute(w, map[string]any{"Driver": b.Driver, "Message": msg})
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
