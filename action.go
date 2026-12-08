package tracks

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	"github.com/tmeire/tracks/i18n"
	"github.com/tmeire/tracks/session"
)

type Action struct {
	// Method is the uppercase HTTP verb for this action
	Method string

	// Path is the url path where this action is served
	Path string

	// Controller is the name of the controller this action is part of
	Controller string

	// Name is the name of the action
	Name string

	// Func is the action that will be executed when this endpoint is invoked
	Func ActionFunc

	// Layout is the name of the base layout for this response
	Layout string

	// Middlewares is a list of middlewares that need to be applied to this action only
	Middlewares []MiddlewareBuilder
}

// ActionFunc is a function that processes an HTTP request and returns either:
// 1. An opaque data object or a Response object with status and message, and
// 2. An error object that satisfies the Go error interface
//
// If the first return value is an opaque data object (not a Response), the status will be set to OK.
type ActionFunc func(r *http.Request) (any, error)

func (a ActionFunc) wrap(controllerName, actionName string, tpl Template, translator *i18n.Translator) *action {
	return &action{
		name:       controllerName + "#" + actionName,
		template:   tpl,
		impl:       a,
		translator: translator,
	}
}

type action struct {
	name       string
	template   Template
	impl       ActionFunc
	translator *i18n.Translator
}

func (a *action) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.GetTracerProvider().Tracer("tracks").Start(r.Context(), a.name)
	defer span.End()

	r = r.WithContext(ctx)

	data, err := a.impl(r)

	var resp *Response

	// If there's an error, create an error response
	if err != nil {
		if appErr, ok := err.(AppError); ok {
			resp = &Response{
				StatusCode: appErr.StatusCode,
				Data: ErrorData{
					Success: false,
					Message: appErr.Message,
					Code:    appErr.Code,
				},
			}
		} else if appErrPtr, ok := err.(*AppError); ok {
			resp = &Response{
				StatusCode: appErrPtr.StatusCode,
				Data: ErrorData{
					Success: false,
					Message: appErrPtr.Message,
					Code:    appErrPtr.Code,
				},
			}
		} else {
			// Unexpected errors are logged in full but never shown to the user
			span.RecordError(err)
			slog.ErrorContext(ctx, "action failed", "action", a.name, "method", r.Method, "path", r.URL.Path, "error", err)
			resp = &Response{
				StatusCode: http.StatusInternalServerError,
				Data: ErrorData{
					Success: false,
					Message: "An internal server error occurred",
					Code:    "INTERNAL_SERVER_ERROR",
				},
			}
		}
	} else if response, ok := data.(*Response); ok {
		// If data is already a Response, use it directly
		resp = response
	} else {
		// If data is an opaque object, create a Response with StatusOK
		resp = &Response{
			StatusCode: http.StatusOK,
			Data:       data,
		}
	}

	a.write(w, r, resp)
}

// WriteResponse writes the response to the http.ResponseWriter based on the
// content type requested by the client
func (a *action) write(w http.ResponseWriter, r *http.Request, resp *Response) {
	// Set any cookies provided in the response
	for _, cookie := range resp.Cookies {
		http.SetCookie(w, cookie)
	}

	// Set the default status code if not provided
	if resp.StatusCode == 0 {
		resp.StatusCode = http.StatusOK
	}

	// Keep redirects in the language of the current page ("/cart" becomes "/nl/cart")
	if resp.Location != "" {
		resp.Location = i18n.LocalizePath(r.Context(), resp.Location)
	}

	// Determine content type based on Accept header
	contentTypes := determineContentType(r)

	var render renderer
	for _, contentType := range contentTypes {
		switch contentType {
		case "application/json":
			render = a.renderJSON
		case "application/xml":
			render = a.renderXML
		case "text/html":
			render = a.renderHTML
		case "text/plain":
			render = a.renderText
		case "*/*":
			render = a.renderHTML
		}
		if render != nil {
			break
		}
	}

	if render == nil {
		w.WriteHeader(http.StatusNotAcceptable)
		return
	}

	err := render(r, w, resp)
	if err == nil {
		return
	}

	trace.SpanFromContext(r.Context()).RecordError(err)
	slog.Warn("failed to render response", "status", resp.StatusCode, "path", r.URL.Path, "error", err)

	// If template rendering fails, fallback to JSON
	w.Header().Set("Content-Type", "application/json")
	if resp.StatusCode != 0 {
		w.WriteHeader(resp.StatusCode)
	}
	jsonErr := json.NewEncoder(w).Encode(resp.Data)
	if jsonErr != nil {
		w.Write([]byte("Error rendering template and marshaling JSON"))
		return
	}
}

// redirectStatus returns the status code of a redirect: the 3xx code the action asked for (e.g. a
// 301 for a moved page), or 303 See Other by default, which suits redirects after a form post.
func redirectStatus(code int) int {
	if code >= 300 && code < 400 {
		return code
	}
	return http.StatusSeeOther
}

type renderer func(r *http.Request, w http.ResponseWriter, resp *Response) error

// statusTemplate returns a request-safe clone of the action's template.
// Dynamic (domain-resolvable) templates resolve per request; both kinds are
// cloned so executing the result never marks the shared template executed —
// html/template forbids Clone after Execute, which would permanently break
// every later render of this action (see renderHTML's non-200 path).
func (a *action) statusTemplate(r *http.Request) (*template.Template, error) {
	if dt, ok := a.template.(*dynamicTemplate); ok {
		return dt.resolve(r).Clone()
	}
	return a.template.Clone()
}

// renderHTML renders an HTML template with the given data
func (a *action) renderHTML(r *http.Request, w http.ResponseWriter, resp *Response) error {
	ctx, span := otel.GetTracerProvider().Tracer("tracks").Start(r.Context(), "action.renderhtml")
	defer span.End()

	if resp.Location != "" {
		// TODO: Not really a fan of hardcoding support for HTMX in here. This feels like we need some kind of hook
		// system here so we can also support libraries like Turbo JS.
		if r.Header.Get("hx-request") == "true" {
			w.Header().Set("HX-Redirect", resp.Location)
			w.WriteHeader(http.StatusAccepted)
			return nil
		}
		w.Header().Set("Location", resp.Location)
		w.WriteHeader(redirectStatus(resp.StatusCode))
		return nil
	}

	if a.template == nil {
		err := fmt.Errorf("template not found")
		span.RecordError(err)
		return err
	}

	if resp.StatusCode != http.StatusOK {
		// Render into a buffer first so a failing template leaves the response untouched and the
		// JSON fallback can still set its own status, and so the status code is sent exactly once.
		// The status template renders on a CLONE: executing the shared template would mark it
		// executed, and html/template forbids cloning an executed template — every later 200
		// render of this action would fail ("cannot Clone ... after it has executed") and fall
		// back to JSON forever.
		statusTpl, err := a.statusTemplate(r)
		if err != nil {
			span.RecordError(err)
			return err
		}
		var buf bytes.Buffer
		if err := statusTpl.ExecuteTemplate(&buf, strconv.Itoa(resp.StatusCode), resp); err != nil {
			span.RecordError(err)
			// If status-specific template fails, return the error to fallback to JSON
			return err
		}
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(resp.StatusCode)
		_, err = w.Write(buf.Bytes())
		return err
	}

	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(resp.StatusCode)

	lang := i18n.LanguageFromContext(ctx)

	vars := ViewVars(ctx)

	// Resolve the correct template (potentially domain-specific)
	tpl, err := a.statusTemplate(r)
	if err != nil {
		return err
	}

	tpl.Funcs(template.FuncMap{
		"t": func(key string, args ...interface{}) any {
			var translation string
			if len(args) == 0 {
				translation = a.translator.Translate(lang, key)
			} else {
				translation = a.translator.TranslateWithParams(lang, key, args...)
			}

			if strings.HasSuffix(translation, " [SafeHTML]") {
				return template.HTML(strings.TrimSuffix(translation, " [SafeHTML]"))
			}
			return translation
		},
		"v": func(key string) any {
			return vars[key]
		},
		"localize": func(path string) string {
			return i18n.LocalizePath(ctx, path)
		},
		"alternates": func() []i18n.Alternate {
			return i18n.Alternates(ctx)
		},
		"alternate_links": func() template.HTML {
			return i18n.AlternateLinks(ctx)
		},
		"canonical_url": func() string {
			return i18n.CanonicalURL(ctx)
		},
		"safe": func(s string) template.HTML {
			return template.HTML(s)
		},
		"csrf_token": func() string {
			return CSRFTokenFromContext(r)
		},
		"csrf_field": func() template.HTML {
			return CSRFField(r)
		},
	})

	// TODO: Write to a buffer and only write to the response on success
	sessionData := session.FromRequest(r)
	var flash map[string]string
	if sessionData != nil {
		flash = session.FlashMessages(r)
	}

	return tpl.ExecuteTemplate(w, "page", struct {
		Session session.Session
		Flash   map[string]string
		Content any
		Vars    map[string]any
	}{
		Session: sessionData,
		Flash:   flash,
		Content: resp.Data,
		Vars:    vars,
	})
}

func (a *action) renderJSON(r *http.Request, w http.ResponseWriter, resp *Response) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)

	return json.NewEncoder(w).Encode(resp.Data)
}

func (a *action) renderXML(r *http.Request, w http.ResponseWriter, resp *Response) error {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(resp.StatusCode)

	return xml.NewEncoder(w).Encode(resp.Data)
}

func (a *action) renderText(r *http.Request, w http.ResponseWriter, resp *Response) error {
	// For plain text, try to convert to string if possible
	if str, ok := resp.Data.(string); ok {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(resp.StatusCode)

		_, err := w.Write([]byte(str))
		return err
	} else if bs, ok := resp.Data.([]byte); ok {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(resp.StatusCode)

		_, err := w.Write(bs)
		return err
	}

	// Fallback to JSON for complex objects but keep the text/plain content type
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)

	return json.NewEncoder(w).Encode(resp.Data)
}

// determineContentType determines the content type based on the file extension in the URL path.
// It returns one of: "application/json", "application/xml", "text/html", or "text/plain" (default).
// The function examines the file extension in the URL path and maps it to the appropriate MIME type.
// If no recognized extension is found, it defaults to "text/plain".
func determineContentType(r *http.Request) []string {
	accept := strings.TrimSpace(r.Header.Get("Accept"))
	if accept == "" {
		return []string{"text/html"}
	}

	var res []string
	for _, t := range strings.Split(accept, ",") {
		res = append(res, strings.TrimSpace(strings.Split(t, ";")[0]))
	}
	return res
}
