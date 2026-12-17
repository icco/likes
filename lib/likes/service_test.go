package likes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"go.icco.me/gutil/logging"
	"go.icco.me/likes/lib/dbtest"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// stub is a source whose results the test controls.
type stub struct {
	items []Item
	err   error
}

func (s *stub) source(name string, kind Kind, accumulate bool) Source {
	return Source{Name: name, Kind: kind, Accumulate: accumulate, Fetch: func(context.Context) ([]Item, error) {
		return s.items, s.err
	}}
}

func newService(t *testing.T, sources ...Source) *Service {
	t.Helper()
	svc, err := New(t.Context(), dbtest.New(t), sources)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return svc
}

func TestDocumentEmpty(t *testing.T) {
	doc, err := newService(t).Document(t.Context())
	if err != nil {
		t.Fatalf("Document: %v", err)
	}
	if doc.Books == nil || len(doc.Books) != 0 {
		t.Errorf("doc = %+v, want empty", doc)
	}
}

func TestRefresh(t *testing.T) {
	books := &stub{items: []Item{
		{Title: "A Wizard of Earthsea", Source: "goodreads"},
		{Title: "The Dispossessed", Source: "goodreads"},
	}}
	feed := &stub{items: []Item{
		{Title: "Arrival", TMDBID: 1, Source: "letterboxd", URL: "first"},
		{Title: "Arrival", TMDBID: 1, Source: "letterboxd", URL: "rewatch"},
	}}
	svc := newService(t,
		books.source("goodreads", Books, false),
		feed.source("letterboxd", Movies, true),
	)
	if _, err := svc.Refresh(t.Context()); err != nil {
		t.Fatalf("first Refresh: %v", err)
	}

	// Goodreads drops a book, the feed rolls Arrival off, then Goodreads
	// goes down.
	books.items = books.items[:1]
	feed.items = []Item{{Title: "Heat", TMDBID: 2, Source: "letterboxd"}}
	if _, err := svc.Refresh(t.Context()); err != nil {
		t.Fatalf("second Refresh: %v", err)
	}
	books.items, books.err = nil, errors.New("goodreads is down")
	results, err := svc.Refresh(t.Context())
	if err == nil || !strings.Contains(err.Error(), "goodreads is down") {
		t.Fatalf("Refresh error = %v, want the goodreads failure", err)
	}
	want := []Result{
		{Source: "goodreads", Count: 1, Error: "goodreads is down"},
		{Source: "letterboxd", Count: 2},
	}
	if !slices.Equal(results, want) {
		t.Errorf("results = %+v, want %+v", results, want)
	}

	doc, err := svc.Document(t.Context())
	if err != nil {
		t.Fatalf("Document: %v", err)
	}
	if got := titles(doc.Books); !slices.Equal(got, []string{"A Wizard of Earthsea"}) {
		t.Errorf("books = %v, want the dropped book gone and the rest kept through the outage", got)
	}
	if got := titles(doc.Movies); !slices.Equal(got, []string{"Arrival", "Heat"}) {
		t.Errorf("movies = %v, want the feed accumulated", got)
	}
	if doc.Movies[0].URL != "first" {
		t.Errorf("movies[0].URL = %q, want the first of the repeated keys", doc.Movies[0].URL)
	}
}

func TestRefreshEmptySource(t *testing.T) {
	books := &stub{items: []Item{{Title: "A Wizard of Earthsea"}}}
	svc := newService(t, books.source("goodreads", Books, false))
	if _, err := svc.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	books.items = nil
	results, err := svc.Refresh(t.Context())
	if err != nil || results[0].Count != 0 {
		t.Errorf("results = %+v, err = %v, want an emptied shelf to clear its rows", results, err)
	}
}

func TestReplace(t *testing.T) {
	feed := &stub{items: []Item{{Title: "Arrival", TMDBID: 1, Source: "letterboxd"}}}
	svc := newService(t,
		Source{Name: "goodreads", Kind: Books},
		feed.source("letterboxd", Movies, true),
	)
	if _, err := svc.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	count, err := svc.Replace(t.Context(), "goodreads", []Item{
		{Title: "A Wizard of Earthsea", Source: "goodreads"},
		{Title: "The Dispossessed", Source: "goodreads"},
	})
	if err != nil || count != 2 {
		t.Fatalf("first Replace = %d, %v, want 2", count, err)
	}
	count, err = svc.Replace(t.Context(), "goodreads", []Item{
		{Title: "The Dispossessed", Source: "goodreads"},
		{Title: "The Left Hand of Darkness", Source: "goodreads"},
	})
	if err != nil || count != 2 {
		t.Fatalf("second Replace = %d, %v, want 2", count, err)
	}

	results, err := svc.Refresh(t.Context())
	if err != nil {
		t.Fatalf("Refresh over a source with no Fetch: %v", err)
	}
	want := []Result{{Source: "goodreads", Count: 2}, {Source: "letterboxd", Count: 1}}
	if !slices.Equal(results, want) {
		t.Errorf("results = %+v, want %+v", results, want)
	}

	doc, err := svc.Document(t.Context())
	if err != nil {
		t.Fatalf("Document: %v", err)
	}
	if got := titles(doc.Books); !slices.Equal(got, []string{"The Dispossessed", "The Left Hand of Darkness"}) {
		t.Errorf("books = %v, want the second upload only, kept through the refresh", got)
	}
	if got := titles(doc.Movies); !slices.Equal(got, []string{"Arrival"}) {
		t.Errorf("movies = %v, want the other source untouched", got)
	}
}

func TestRefreshBusy(t *testing.T) {
	svc := newService(t)
	svc.running.Lock()
	defer svc.running.Unlock()
	if _, err := svc.Refresh(t.Context()); !errors.Is(err, ErrBusy) {
		t.Errorf("Refresh = %v, want ErrBusy", err)
	}
}

func TestDatabaseErrors(t *testing.T) {
	books := &stub{items: []Item{{Title: "A Wizard of Earthsea"}}}
	svc := newService(t, books.source("goodreads", Books, false))

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := New(canceled, svc.db, nil); err == nil {
		t.Error("New with a canceled context succeeded, want error")
	}

	if err := svc.db.Migrator().DropTable(&record{}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Refresh(t.Context()); err == nil {
		t.Error("Refresh without the items table succeeded, want error")
	}
	if _, err := svc.Document(t.Context()); err == nil {
		t.Error("Document without the items table succeeded, want error")
	}
	w := httptest.NewRecorder()
	svc.ServeLikes(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("ServeLikes status = %d, want 500", w.Code)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/import/goodreads", strings.NewReader("Heat\n"))
	req.Header.Set("Authorization", "Bearer s3cret")
	w = httptest.NewRecorder()
	svc.ServeImport("goodreads", "s3cret", parseLines)(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Errorf("ServeImport status = %d, want 500", w.Code)
	}
}

func TestServeLikes(t *testing.T) {
	books := &stub{items: []Item{{Title: "A Wizard of Earthsea", Source: "goodreads"}}}
	svc := newService(t, books.source("goodreads", Books, false))

	if _, err := svc.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	svc.ServeLikes(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if w.Code != http.StatusOK {
		t.Errorf("status = %d", w.Code)
	}
	var doc map[string][]Item
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, k := range []string{"books", "movies", "tv"} {
		if doc[k] == nil {
			t.Errorf("key %q missing or null in %s", k, w.Body.String())
		}
	}
	if len(doc) != 3 {
		t.Errorf("got keys %v, want exactly books, movies, tv", doc)
	}
}

func TestServeCron(t *testing.T) {
	books := &stub{items: []Item{{Title: "A Wizard of Earthsea"}}}
	svc := newService(t, books.source("goodreads", Books, false))

	core, logs := observer.New(zap.InfoLevel)
	ctx := logging.NewContext(t.Context(), zap.New(core).Sugar())
	cron := func(name string) {
		t.Helper()
		w := httptest.NewRecorder()
		svc.ServeCron(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/cron", nil))
		if w.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", name, w.Code)
		}
		svc.background.Wait()
	}

	cron("ok")
	if doc, err := svc.Document(t.Context()); err != nil || len(doc.Books) != 1 {
		t.Errorf("ok: books = %+v, err = %v, want the refresh saved", doc.Books, err)
	}

	books.err = errors.New("anilist: 429 Too Many Requests")
	cron("failure")
	if got := logs.FilterMessage("refresh source failed").FilterField(zap.String("error", books.err.Error())).Len(); got != 1 {
		t.Errorf("failure: logged %d source errors, want 1: %+v", got, logs.All())
	}

	svc.running.Lock()
	defer svc.running.Unlock()
	cron("busy")
	if got := logs.FilterMessage("refresh already running").Len(); got != 1 {
		t.Errorf("busy: logged %d busy messages, want 1", got)
	}
}

// parseLines is an import parser that reads one title per line and rejects
// a body holding "bad".
func parseLines(r io.Reader) ([]Item, error) {
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if strings.Contains(string(body), "bad") {
		return nil, errors.New("not an export")
	}
	var items []Item
	for title := range strings.Lines(string(body)) {
		items = append(items, Item{Title: strings.TrimSpace(title), Source: "goodreads"})
	}
	return items, nil
}

func TestServeImport(t *testing.T) {
	svc := newService(t, Source{Name: "goodreads", Kind: Books})
	post := func(h http.HandlerFunc, auth, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/import/goodreads", strings.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h(w, req)
		return w
	}
	h := svc.ServeImport("goodreads", "s3cret", parseLines)

	w := post(h, "Bearer s3cret", "A Wizard of Earthsea\nThe Dispossessed\n")
	if w.Code != http.StatusOK {
		t.Fatalf("upload status = %d, body %s", w.Code, w.Body.String())
	}
	var res Result
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
	if want := (Result{Source: "goodreads", Count: 2}); res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}

	rejected := map[string]struct {
		handler http.HandlerFunc
		auth    string
		body    string
		want    int
	}{
		"no token":         {h, "", "Heat\n", http.StatusUnauthorized},
		"wrong token":      {h, "Bearer nope", "Heat\n", http.StatusUnauthorized},
		"not bearer":       {h, "s3cret", "Heat\n", http.StatusUnauthorized},
		"token unset":      {svc.ServeImport("goodreads", "", parseLines), "Bearer ", "Heat\n", http.StatusUnauthorized},
		"unparseable":      {h, "Bearer s3cret", "bad\n", http.StatusBadRequest},
		"no five-star row": {h, "Bearer s3cret", "", http.StatusBadRequest},
		"too large":        {h, "Bearer s3cret", strings.Repeat("a", maxImportBytes+1), http.StatusBadRequest},
	}
	for name, tc := range rejected {
		t.Run(name, func(t *testing.T) {
			if w := post(tc.handler, tc.auth, tc.body); w.Code != tc.want {
				t.Errorf("status = %d, want %d, body %s", w.Code, tc.want, w.Body.String())
			}
		})
	}

	doc, err := svc.Document(t.Context())
	if err != nil {
		t.Fatalf("Document: %v", err)
	}
	if got := titles(doc.Books); !slices.Equal(got, []string{"A Wizard of Earthsea", "The Dispossessed"}) {
		t.Errorf("books = %v, want the upload kept through every rejected request", got)
	}
}
