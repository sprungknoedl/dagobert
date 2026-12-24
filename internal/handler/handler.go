// Package handler implements the HTTP handlers that make up the dagobert web app.
package handler

import (
	"cmp"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/go-playground/form/v4"
	"github.com/sprungknoedl/dagobert/internal/auth"
	"github.com/sprungknoedl/dagobert/internal/model"
	"github.com/sprungknoedl/dagobert/internal/modules"
	"github.com/sprungknoedl/dagobert/internal/views"
	"github.com/sprungknoedl/dagobert/pkg/attck"
	"github.com/sprungknoedl/dagobert/pkg/fp"
	"github.com/sprungknoedl/dagobert/pkg/timesketch"
	"github.com/sprungknoedl/dagobert/pkg/valid"
)

// openCSV reads the first record, retrying with ; when the comma parse gets
// the field count wrong (Excel often exports CSVs with ;).
func openCSV(f io.ReadSeeker, numFields int) (*csv.Reader, []string, error) {
	cr := csv.NewReader(f)
	cr.FieldsPerRecord = numFields
	first, err := cr.Read()
	if errors.Is(err, csv.ErrFieldCount) {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, nil, err
		}
		cr = csv.NewReader(f)
		cr.Comma = ';'
		cr.FieldsPerRecord = numFields
		first, err = cr.Read()
	}
	return cr, first, err
}

func previewCSV(f io.ReadSeeker, spec views.CSVSpec, partial bool) views.CSVPreview {
	cr, first, err := openCSV(f, len(spec.Columns))
	var rows [][]string
	if err == nil && !slices.EqualFunc(first, spec.Columns, strings.EqualFold) {
		rows = append(rows, first)
	}

	line := 1
	for err == nil && len(rows) <= 10 {
		line++
		var rec []string
		if rec, err = cr.Read(); err == nil {
			rows = append(rows, rec)
		}
	}

	// A partial upload is only the file's first 256 KiB, so its last record
	// may be cut off: drop it, or ignore its error if nothing follows it.
	if partial && errors.Is(err, io.EOF) && len(rows) > 0 {
		rows = rows[:len(rows)-1]
	} else if partial && line > 1 && err != nil && !errors.Is(err, io.EOF) {
		if _, next := cr.Read(); errors.Is(next, io.EOF) {
			err = io.EOF
		}
	}

	if err != nil && !errors.Is(err, io.EOF) {
		return views.CSVPreview{Error: fmt.Sprintf("Row %d: %s", line, err)}
	}
	return views.CSVPreview{Rows: rows[:min(len(rows), 10)]}
}

// ImportCSV drives a CSV import inside a single transaction: every row's
// callback error is collected instead of failing fast, and nothing commits
// unless every row succeeds. This makes a partial (fixed-up) re-upload of the
// same file always safe, regardless of whether the CSV carries IDs.
//
// A row's error buckets by type, mirroring the Decode/Render convention used
// for regular form saves: a valid.ValidationError is a 400/Warn-severity
// failure, anything else is 500/Err-severity. CSV structural errors (e.g. a
// line with the wrong field count) are wrapped as a ValidationError, since
// encoding/csv keeps reading past them — they are collected like any other
// row failure, not treated as fatal.
func ImportCSV(store *model.Store, w http.ResponseWriter, r *http.Request, redirectURI string, spec views.CSVSpec, cb func(tx *model.Store, rec []string) error) {
	if r.Method == http.MethodGet && r.URL.Query().Has("sample") {
		w.Header().Set("Content-Disposition", `attachment; filename="sample.csv"`)
		w.WriteHeader(http.StatusOK)
		cw := csv.NewWriter(w)
		cw.Write(spec.Columns)
		cw.Write(spec.Sample)
		cw.Flush()
		if err := cw.Error(); err != nil {
			slog.Error("failed to write sample csv", "err", err, "raddr", r.RemoteAddr, "method", r.Method, "url", r.URL)
		}
		return
	}
	if r.Method == http.MethodGet {
		Render(w, r, http.StatusOK, views.ImportDialog(spec, r.URL.Path, views.CSVPreview{}), nil)
		return
	}

	fr, fh, err := r.FormFile("file")
	if err != nil {
		Warn(w, r, err)
		return
	}

	if r.FormValue("preview") != "" {
		preview := previewCSV(fr, spec, r.FormValue("partial") != "")
		preview.File = fh.Filename
		Render(w, r, http.StatusOK, views.ImportDialog(spec, r.URL.Path, preview), nil)
		return
	}

	cr, rec, err := openCSV(fr, len(spec.Columns))
	if err != nil {
		Warn(w, r, err)
		return
	}

	var rowErrors []views.ImportRowError
	serverErr := false
	imported := 0
	errRowsFailed := errors.New("import has row errors")

	txErr := store.Transaction(func(tx *model.Store) error {
		// a first row that isn't the header is data, so headerless files lose nothing
		line := 1
		if slices.EqualFunc(rec, spec.Columns, strings.EqualFold) {
			line++
			rec, err = cr.Read()
		}
		for ; !errors.Is(err, io.EOF); line++ {
			var rowErr error
			if err != nil {
				rowErr = valid.ValidationError{"Row": valid.Condition{Name: "Row", Invalid: true, Message: err.Error()}}
			} else {
				rowErr = cb(tx, rec)
			}

			if rowErr == nil {
				imported++
			} else if vr, ok := errors.AsType[valid.ValidationError](rowErr); ok {
				slog.Warn("csv row import failed", "err", vr, "row", line, "raddr", r.RemoteAddr, "method", r.Method, "url", r.URL)
				rowErrors = append(rowErrors, views.ImportRowError{Row: line, Message: vr.Error()})
			} else {
				slog.Error("csv row import failed", "err", rowErr, "row", line, "raddr", r.RemoteAddr, "method", r.Method, "url", r.URL)
				rowErrors = append(rowErrors, views.ImportRowError{Row: line, Message: rowErr.Error()})
				serverErr = true
			}
			rec, err = cr.Read()
		}

		if len(rowErrors) > 0 {
			return errRowsFailed
		}
		return nil
	})

	if txErr != nil && !errors.Is(txErr, errRowsFailed) {
		Err(w, r, txErr)
		return
	}

	if len(rowErrors) > 0 {
		status := http.StatusUnprocessableEntity
		if serverErr {
			status = http.StatusInternalServerError
		}
		Render(w, r, status, views.ImportErrors(rowErrors), rowErrors)
		return
	}

	SetFlashToast(w, fmt.Sprintf("Imported %d record%s.", imported, fp.If(imported == 1, "", "s")))
	http.Redirect(w, r, redirectURI, http.StatusSeeOther)
}

func ListModules[T any](h *Handler, w http.ResponseWriter, r *http.Request, fn func(cid string, oid string) (T, error)) {
	oid := r.PathValue("id")
	cid := r.PathValue("cid")
	obj, err := fn(cid, oid)
	if err != nil {
		Err(w, r, err)
		return
	}

	modules := modules.Supported(obj)
	list, err := h.Store.GetJobs(oid)
	if err != nil {
		Err(w, r, err)
		return
	}

	jobs := fp.ToMap(list, func(j model.Job) string { return j.Name })
	runs := fp.Apply(modules, func(m model.Module) views.Job {
		// jobs[m.Name()] is the zero Job when the module never ran for this
		// object; the view relies on Name for the title and the schedule form
		job := jobs[m.Name()]
		job.Name = m.Name()
		return views.Job{
			Module: m,
			Job:    job,
		}
	})

	slices.SortFunc(runs, func(a, b views.Job) int { return cmp.Compare(a.Name, b.Name) })
	Render(w, r, http.StatusOK, views.ModuleList(h.Env(r), runs), nil)
}

// ScheduleModule pushes a job for obj's module and re-renders the module list.
// scheduled, if given, runs in the same transaction as the job push (e.g. to
// write an access log entry) with the object and the scheduled module's name;
// an error there rolls back the job push too.
func ScheduleModule[T any](h *Handler, w http.ResponseWriter, r *http.Request, fn func(cid string, oid string) (T, error), scheduled ...func(tx *model.Store, cid, oid string, obj T, module string) error) {
	oid := r.PathValue("id")
	cid := r.PathValue("cid")
	obj, err := fn(cid, oid)
	if err != nil {
		Err(w, r, err)
		return
	}

	dto := model.Job{}
	err = Decode(h.Store, r, &dto, nil)
	if err != nil {
		Err(w, r, err)
		return
	}

	kase, err := h.Store.GetCase(cid)
	if err != nil {
		Err(w, r, err)
		return
	}

	err = h.Store.Transaction(func(tx *model.Store) error {
		if err := tx.PushJob(model.Job{
			ID:       fp.Random(10),
			Name:     dto.Name,
			Status:   "Scheduled",
			Case:     kase,
			ObjectID: oid,
			Object:   model.Object{Payload: obj},
			Settings: dto.Settings,
		}); err != nil {
			return err
		}

		for _, cb := range scheduled {
			if err := cb(tx, cid, oid, obj, dto.Name); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		Err(w, r, err)
		return
	}

	ListModules(h, w, r, fn)
}

func Warn(w http.ResponseWriter, r *http.Request, err error) {
	if err == nil {
		return
	}

	slog.Warn("400: Bad Request",
		"err", err,
		"raddr", r.RemoteAddr,
		"method", r.Method,
		"url", r.URL)
	if wantsJSON(r) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		if err := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); err != nil {
			slog.Error("failed to encode error response", "err", err, "raddr", r.RemoteAddr, "method", r.Method, "url", r.URL)
		}
		return
	}
	w.WriteHeader(http.StatusBadRequest)
	if err := views.ToastWarning(err).Render(r.Context(), w); err != nil {
		slog.Error("failed to render template", "err", err, "raddr", r.RemoteAddr, "method", r.Method, "url", r.URL)
	}
}

func Err(w http.ResponseWriter, r *http.Request, err error) {
	if err == nil {
		return
	}

	slog.Error("500: Internal Server Error",
		"err", err,
		"raddr", r.RemoteAddr,
		"method", r.Method,
		"url", r.URL)
	if wantsJSON(r) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		if err := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); err != nil {
			slog.Error("failed to encode error response", "err", err, "raddr", r.RemoteAddr, "method", r.Method, "url", r.URL)
		}
		return
	}
	w.WriteHeader(http.StatusInternalServerError)
	if err := views.ToastError(err).Render(r.Context(), w); err != nil {
		slog.Error("failed to render template", "err", err, "raddr", r.RemoteAddr, "method", r.Method, "url", r.URL)
	}
}

func NotFound(w http.ResponseWriter, r *http.Request, err error) {
	if err == nil {
		return
	}

	slog.Warn("404: Not Found",
		"err", err,
		"raddr", r.RemoteAddr,
		"method", r.Method,
		"url", r.URL)
	if wantsJSON(r) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		if err := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); err != nil {
			slog.Error("failed to encode error response", "err", err, "raddr", r.RemoteAddr, "method", r.Method, "url", r.URL)
		}
		return
	}
	w.WriteHeader(http.StatusNotFound)
	if err := views.ToastError(err).Render(r.Context(), w); err != nil {
		slog.Error("failed to render template", "err", err, "raddr", r.RemoteAddr, "method", r.Method, "url", r.URL)
	}
}

func Forbidden(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(http.StatusText(http.StatusForbidden))) //nolint:errcheck // status already sent; nothing left to do on a body write failure
}

func JoinV(errs ...error) error {
	verrs := fp.Apply(fp.Filter(errs,
		func(err error) bool { _, ok := errors.AsType[valid.ValidationError](err); return ok }),
		func(in error) valid.ValidationError { vr, _ := errors.AsType[valid.ValidationError](in); return vr })
	other := fp.Filter(errs,
		func(err error) bool { _, ok := errors.AsType[valid.ValidationError](err); return err != nil && !ok })
	if len(other) > 0 {
		return errors.Join(other...)
	}

	vr := valid.ValidationError{}
	for _, m := range verrs {
		maps.Copy(vr, m)
	}

	if vr.Valid() {
		return nil
	} else {
		return vr
	}
}

func Decode[T any](db *model.Store, r *http.Request, dst T, validator func(T, model.ValueLists) valid.ValidationError) error {
	if isJSONBody(r) {
		if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
			return err
		}
		return runValidator(db, dst, validator)
	}

	if strings.Contains(r.Header.Get("Content-Type"), "multipart/form-data") {
		if err := r.ParseMultipartForm(10 * 1024 * 1024); err != nil {
			return err
		}
	}

	if err := r.ParseForm(); err != nil {
		return err
	}

	decoder := form.NewDecoder()
	decoder.RegisterCustomTypeFunc(func(vals []string) (any, error) {
		if len(vals) == 0 || vals[0] == "" {
			return model.Time{}, nil
		}
		var t model.Time
		if err := t.UnmarshalText([]byte(vals[0])); err != nil {
			return nil, err
		}
		return t, nil
	}, model.Time{})
	decoder.RegisterCustomTypeFunc(func(vals []string) (any, error) {
		if len(vals) == 0 || vals[0] == "" {
			return model.Date{}, nil
		}
		var d model.Date
		if err := d.UnmarshalText([]byte(vals[0])); err != nil {
			return nil, err
		}
		return d, nil
	}, model.Date{})
	if err := decoder.Decode(dst, r.PostForm); err != nil {
		return err
	}

	return runValidator(db, dst, validator)
}

func runValidator[T any](db *model.Store, dst T, validator func(T, model.ValueLists) valid.ValidationError) error {
	if validator == nil {
		return nil
	}
	valueLists, err := db.ListValueLists()
	if err != nil {
		return err
	}
	if vr := validator(dst, valueLists); !vr.Valid() {
		return vr
	}
	return nil
}

// Handler holds the process-wide dependencies shared by all HTTP handlers.
// All handler methods hang off this one struct; routes are registered in init.go.
type Handler struct {
	Store      *model.Store
	ACL        *auth.ACL
	Mitre      *attck.KB
	Timesketch *timesketch.Client

	// TimerWarning and TimerDanger are the remaining-time thresholds at which a
	// deadline timer changes color.
	TimerWarning time.Duration
	TimerDanger  time.Duration
}

func (h *Handler) Env(r *http.Request) views.Env {
	kase := GetCase(h.Store, r)
	user := GetUser(r)
	valueLists, _ := h.Store.ListValueLists()
	custom, _ := h.Store.ListCustomAttributes()

	// open timers of the case, nearest deadline first, for the deadline bar
	var timers []model.Task
	if kase.ID != "" && !kase.IsTemplate {
		tasks, _ := h.Store.ListTasks(kase.ID)
		for _, t := range tasks {
			if t.Timer && !t.Done && !t.DateDue.IsZero() {
				timers = append(timers, t)
			}
		}
	}

	// built on first use, as JSON responses never check
	var allowed func(method, url string) (bool, error)
	return views.Env{
		Route:            r.URL.Path,
		Case:             kase,
		User:             user,
		ValueLists:       valueLists,
		CustomAttributes: custom,
		Timers:           timers,
		TimerWarning:     h.TimerWarning,
		TimerDanger:      h.TimerDanger,
		Allowed: func(method, url string) (string, bool) {
			if allowed == nil {
				var err error
				if allowed, err = h.ACL.UserEnforcer(user.ID); err != nil {
					slog.Error("failed to build user enforcer", "uid", user.ID, "err", err)
					allowed = func(string, string) (bool, error) { return false, err }
				}
			}
			ok, _ := allowed(method, url)
			return url, ok
		},
	}
}

// CollectCustom assembles the custom-attribute map from the form's cattr_*
// inputs after Decode has run. The Custom model field is tagged form:"-", so a
// broken custom section can never fail the core decode/save. Empty values are
// dropped (empty = delete the key); serialization is handled by Custom.Value.
// A JSON body carries Custom itself, so decoded only loses its empty values.
func CollectCustom(r *http.Request, decoded model.Custom) model.Custom {
	if isJSONBody(r) {
		maps.DeleteFunc(decoded, func(_, val string) bool { return val == "" })
		return decoded
	}
	custom := model.Custom{}
	for key, vals := range r.PostForm {
		label, ok := strings.CutPrefix(key, "cattr_")
		if !ok || len(vals) == 0 || vals[0] == "" {
			continue
		}
		custom[label] = vals[0]
	}
	return custom
}

func isJSONBody(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Content-Type"), "application/json")
}

// isPatch reports whether r saves an existing record from a JSON body. Such a
// save is a partial update, fields missing from the body keep their value. Form
// saves replace the record, as an unchecked checkbox is sent as a missing field.
func isPatch(r *http.Request) bool {
	id := r.PathValue("id")
	return isJSONBody(r) && id != "" && id != "new"
}

// LoadForPatch prefills dst with the stored record for a partial update, so that
// decoding the body merges over it. It answers the request and returns false if
// there is no such record.
func LoadForPatch[T any](w http.ResponseWriter, r *http.Request, dst *T, getfn func(cid string, id string) (T, error)) bool {
	if !isPatch(r) {
		return true
	}

	obj, err := getfn(r.PathValue("cid"), r.PathValue("id"))
	if errors.Is(err, model.ErrNotFound) {
		NotFound(w, r, err)
		return false
	} else if err != nil {
		Err(w, r, err)
		return false
	}

	*dst = obj
	return true
}

func GetUser(r *http.Request) model.User {
	user, err := auth.CurrentUser(r)
	if err != nil {
		slog.Error("failed to get current user", "err", err)
		return model.User{}
	}

	return *user
}

func GetCase(store *model.Store, r *http.Request) model.Case {
	cid := r.PathValue("cid")
	kase, _ := store.GetCase(cid)
	return kase
}

func GetObject[T any](id string, obj T, getfn func(string) (T, error)) (T, error) {
	if id != "new" {
		return getfn(id)
	}

	return obj, nil
}

func ServeDir(prefix string, root fs.FS) http.Handler {
	fs := http.FileServer(http.FS(root))
	return http.StripPrefix(prefix, fs)
}

// wantsJSON reports whether the response should be JSON rather than HTML.
// ApiKeyMiddleware defaults the Accept header for keyed clients that sent none,
// so this is the single predicate the whole response path consults.
func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

// Render renders c for browser clients. When the client wants JSON and data is
// non-nil, it marshals data instead.
func Render(w http.ResponseWriter, r *http.Request, status int, c templ.Component, data any) {
	if wantsJSON(r) && data != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(data); err != nil {
			slog.Error("failed to encode json response",
				"err", err,
				"raddr", r.RemoteAddr,
				"method", r.Method,
				"status", status,
				"url", r.URL)
		}
		return
	}

	w.WriteHeader(status)
	if err := c.Render(r.Context(), w); err != nil {
		slog.Error("failed to render template",
			"err", err,
			"raddr", r.RemoteAddr,
			"method", r.Method,
			"status", status,
			"url", r.URL)
	}
}

// RedirectAfterSave issues the post-save redirect to a list page for browser
// (Unpoly) clients, but answers JSON clients with 201 Created and the saved
// record. API clients follow 3xx redirects automatically; bouncing them to an
// HTML list page they may not be permitted to read (e.g. a create-only Donald
// key) would turn a successful write into a spurious 403.
//
// SetFlashToast stages a success toast for the page this redirect lands on
// (see its doc comment for why it can't just be a header on this response),
// closing the overlay the save form opened in and showing the toast
// client-side (dagobert.js); harmless when there is no overlay to accept (a
// directly-navigated root-layer save just redirects).
func RedirectAfterSave(w http.ResponseWriter, r *http.Request, url string, record any) {
	if wantsJSON(r) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		if err := json.NewEncoder(w).Encode(record); err != nil {
			slog.Error("failed to encode json response", "err", err, "raddr", r.RemoteAddr, "method", r.Method, "url", r.URL)
		}
		return
	}
	SetFlashToast(w, "Successfully saved record.")
	http.Redirect(w, r, url, http.StatusSeeOther)
}
