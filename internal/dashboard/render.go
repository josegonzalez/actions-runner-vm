package dashboard

import (
	"bytes"
	"database/sql"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/pkg/version"
)

// View is what every page template is executed with: the page's own Data
// and what the layout shows around it.
type View struct {
	// Title is the page title, before " - arvm".
	Title string
	// Nav names the masthead link of the page.
	Nav string
	// Token is the signed-in token, or nil.
	Token *store.Token
	// CanWrite and CanAdmin say which buttons to show.
	CanWrite bool
	CanAdmin bool
	// PausedSince is zero unless arvm is paused and the visitor may read that.
	PausedSince time.Time
	// Flashes are the messages shown above the page content.
	Flashes []Flash
	// Version and Problem are shown in the footer. Problem is why arvm cannot get
	// jobs, or empty if it can.
	Version string
	Problem string
	// Data is the page's own data.
	Data any
}

// renderer executes the page templates.
type renderer struct {
	pages map[string]*template.Template
}

var funcs = template.FuncMap{
	"time": func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	},
	"join": strings.Join,
	"cost": func(cost *float64) string {
		if cost == nil {
			return ""
		}
		return strconv.FormatFloat(*cost, 'f', 4, 64)
	},
	"resources": resources,
	"navItem": func(current, name, url, label string) navItem {
		return navItem{Active: current == name, URL: url, Label: label}
	},
}

// resources describes what a job used, as far as it is known. The CPUs are the average
// over the time that the job took. The spaces are chosen so that lines break well.
func resources(j *store.Job) []string {
	var parts []string
	if took := j.CompletedAt.Time.Sub(j.StartedAt.Time); j.Usage.CPUSeconds.Valid && j.CompletedAt.Valid && j.StartedAt.Valid && took > 0 {
		parts = append(parts, fmt.Sprintf("%.1f\u00a0CPUs", j.Usage.CPUSeconds.Float64/took.Seconds()))
	}
	for _, p := range []struct {
		bytes sql.NullInt64
		text  string
	}{
		{j.Usage.MemoryPeakBytes, "memory"},
		{j.Usage.DiskUsedBytes, "disk"},
		{j.Usage.DiskEndBytes, "disk at the end"},
	} {
		if mb := store.WholeMB(p.bytes); mb != nil {
			parts = append(parts, fmt.Sprintf("%d\u00a0MB\u00a0%s", *mb, p.text))
		}
	}
	return parts
}

// navItem is a masthead link.
type navItem struct {
	Active bool
	URL    string
	Label  string
}

// newRenderer parses layout.html, every file in partials/, and each page
// under pages/, which is named by its file name without ".html". Each page
// defines "content".
func newRenderer(fsys fs.FS) (*renderer, error) {
	rd := &renderer{pages: map[string]*template.Template{}}
	base, err := template.New("layout.html").Funcs(funcs).ParseFS(fsys, "layout.html", "partials/*.html")
	if err != nil {
		return nil, fmt.Errorf("dashboard: templates: %w", err)
	}
	pages, err := fs.Glob(fsys, "pages/*.html")
	if err != nil {
		return nil, err
	}
	for _, p := range pages {
		t, err := base.Clone()
		if err != nil {
			return nil, err
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return nil, err
		}
		if _, err := t.New(p).Parse(string(b)); err != nil {
			return nil, fmt.Errorf("dashboard: templates: %w", err)
		}
		if t.Lookup("content") == nil {
			return nil, fmt.Errorf("dashboard: templates: %s does not define \"content\"", p)
		}
		rd.pages[strings.TrimSuffix(path.Base(p), ".html")] = t
	}
	return rd, nil
}

// execute runs the template named tmpl of page into a buffer, so a template
// error never leaves a half-written page.
func (rd *renderer) execute(page, tmpl string, data any) (*bytes.Buffer, error) {
	t, ok := rd.pages[page]
	if !ok {
		return nil, fmt.Errorf("dashboard: no page %s", page)
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, tmpl, data); err != nil {
		return nil, fmt.Errorf("dashboard: render %s: %w", page, err)
	}
	return &buf, nil
}

// view returns the layout's data for a request.
func (d *Dashboard) view(w http.ResponseWriter, r *http.Request, title, nav string, data any) View {
	var pausedSince time.Time
	if d.canRead(r) {
		pausedSince, _ = d.deps.PoolMgr.Paused()
	}
	return View{
		Title:    title,
		Nav:      nav,
		Token:    tokenFrom(r),
		CanWrite: d.can(r, store.ScopeWrite),
		CanAdmin: d.can(r, store.ScopeAdmin),

		PausedSince: pausedSince,

		Flashes: d.flasher().Take(w, r),
		Version: version.Info(),
		Problem: d.problem(r),
		Data:    data,
	}
}

// problem returns why arvm cannot get jobs, or an empty text. Those who may not read
// only learn what /ready says, since the footer is also on the sign-in page and on the
// page that refuses a host name.
func (d *Dashboard) problem(r *http.Request) string {
	names := d.deps.Disconnected()
	if len(names) == 0 {
		return ""
	}
	if !d.canRead(r) {
		return "not ready"
	}
	return "no connection to " + strings.Join(names, " and ")
}

// render writes a whole page.
func (d *Dashboard) render(w http.ResponseWriter, r *http.Request, status int, page, title, nav string, data any) {
	d.write(w, r, status, page, "layout", d.view(w, r, title, nav, data))
}

// write executes a template of a page and sends it with the page headers.
func (d *Dashboard) write(w http.ResponseWriter, r *http.Request, status int, page, tmpl string, data any) {
	buf, err := d.pages.execute(page, tmpl, data)
	if err != nil {
		d.deps.Log.Error().Err(err).Msg("Failed to render a dashboard page")
		d.headers().Set(w.Header())
		http.Error(w, "Failed to render the page", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	d.headers().Set(h)
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// errorPage is the Data of the error page.
type errorPage struct {
	Status  int
	Title   string
	Message string
	// SignIn links to the sign-in page instead of the overview
	SignIn bool
}

// renderError writes an error page.
func (d *Dashboard) renderError(w http.ResponseWriter, r *http.Request, status int, title, message string) {
	d.render(w, r, status, "error", title, "", errorPage{Status: status, Title: title, Message: message})
}

// hostError answers 403 to a request that has to sign in or use another name
// for the server: a page, or for htmx a flash message.
func (d *Dashboard) hostError(w http.ResponseWriter, r *http.Request, message string) {
	if isHTMX(r) {
		setFlashTrigger(w, message)
		w.WriteHeader(http.StatusForbidden)
		return
	}
	const title = "Not allowed"
	d.render(w, r, http.StatusForbidden, "error", title, "", errorPage{Status: http.StatusForbidden, Title: title, Message: message, SignIn: true})
}

// setSuccessTrigger is like setFlashTrigger, for a message that is not an error.
func setSuccessTrigger(w http.ResponseWriter, message string) {
	setTrigger(w, Flash{Kind: FlashSuccess, Message: message})
}

// serverError answers 500: a page, or for htmx a flash message.
func (d *Dashboard) serverError(w http.ResponseWriter, r *http.Request, message string) {
	if isHTMX(r) {
		setFlashTrigger(w, message)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	d.renderError(w, r, http.StatusInternalServerError, "Something went wrong", message)
}

// notFound answers 404: a page, or for htmx a flash message.
func (d *Dashboard) notFound(w http.ResponseWriter, r *http.Request, message string) {
	if isHTMX(r) {
		setFlashTrigger(w, message)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	d.renderError(w, r, http.StatusNotFound, "Not found", message)
}
