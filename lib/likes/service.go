package likes

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.icco.me/gutil/logging"
	"go.icco.me/gutil/render"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrBusy is returned by Refresh while another refresh is running.
var ErrBusy = errors.New("likes: refresh already running")

// record is an Item stored under the source that fetched it.
type record struct {
	Feed      string `gorm:"primaryKey"`
	ItemKey   string `gorm:"primaryKey"`
	Item      `gorm:"embedded"`
	UpdatedAt time.Time
}

// TableName keeps the table name stable if record is renamed.
func (record) TableName() string { return "items" }

// Result reports one source's outcome from a refresh.
type Result struct {
	Source string `json:"source"`
	Count  int    `json:"count"`
	Error  string `json:"error,omitempty"`
}

// Service refreshes sources into Postgres and serves the merged document.
type Service struct {
	db         *gorm.DB
	sources    []Source
	running    sync.Mutex
	background sync.WaitGroup
}

// New migrates the schema and returns a Service over sources. Source order
// sets which duplicate wins.
func New(ctx context.Context, db *gorm.DB, sources []Source) (*Service, error) {
	if err := db.WithContext(ctx).AutoMigrate(&record{}); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return &Service{db: db, sources: sources}, nil
}

// Document returns the current document.
func (s *Service) Document(ctx context.Context) (Document, error) {
	var rows []record
	if err := s.db.WithContext(ctx).Order("feed, item_key").Find(&rows).Error; err != nil {
		return Document{}, fmt.Errorf("load items: %w", err)
	}
	byFeed := map[string][]Item{}
	for _, r := range rows {
		byFeed[r.Feed] = append(byFeed[r.Feed], r.Item)
	}
	return buildDocument(s.sources, byFeed), nil
}

// Refresh fetches every source and saves the result. A source that fails
// keeps its previous items, and its error is joined into the returned error.
func (s *Service) Refresh(ctx context.Context) ([]Result, error) {
	if !s.running.TryLock() {
		return nil, ErrBusy
	}
	defer s.running.Unlock()

	results := make([]Result, 0, len(s.sources))
	var errs []error
	for _, src := range s.sources {
		res := Result{Source: src.Name}
		count, err := s.refreshSource(ctx, src)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", src.Name, err))
			res.Error = err.Error()
		}
		res.Count = count
		results = append(results, res)
	}
	return results, errors.Join(errs...)
}

// refreshSource fetches one source and saves the result: replacing its rows,
// or adding to them for an accumulating source. A source that fails, or has
// no Fetch, keeps its rows. It returns how many rows the source has
// afterwards.
func (s *Service) refreshSource(ctx context.Context, src Source) (int, error) {
	if src.Fetch == nil {
		return s.store(ctx, src.Name, nil, false)
	}
	items, err := src.Fetch(ctx)
	if err != nil {
		count, countErr := s.store(ctx, src.Name, nil, false)
		return count, errors.Join(err, countErr)
	}
	return s.store(ctx, src.Name, items, !src.Accumulate)
}

// Replace swaps the items stored under source for items and returns how many
// it has afterwards. It is how a source with no Fetch gets its items.
func (s *Service) Replace(ctx context.Context, source string, items []Item) (int, error) {
	return s.store(ctx, source, items, true)
}

// store writes items under feed in one transaction, first clearing the feed's
// rows when replace is set, and returns how many rows it has afterwards.
func (s *Service) store(ctx context.Context, feed string, items []Item, replace bool) (int, error) {
	var count int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if replace {
			if err := tx.Where("feed = ?", feed).Delete(&record{}).Error; err != nil {
				return fmt.Errorf("clear: %w", err)
			}
		}
		if rows := records(feed, items); len(rows) > 0 {
			if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).CreateInBatches(rows, 100).Error; err != nil {
				return fmt.Errorf("save: %w", err)
			}
		}
		return tx.Model(&record{}).Where("feed = ?", feed).Count(&count).Error
	})
	return int(count), err
}

// records converts items to rows, dropping repeats of a key so one insert
// never touches the same row twice.
func records(feed string, items []Item) []record {
	seen := map[string]bool{}
	var out []record
	for _, it := range items {
		k := it.key()
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, record{Feed: feed, ItemKey: k, Item: it})
	}
	return out
}

// ServeLikes writes the document as JSON.
func (s *Service) ServeLikes(w http.ResponseWriter, r *http.Request) {
	log := logging.FromContext(r.Context())
	doc, err := s.Document(r.Context())
	if err != nil {
		log.Errorw("load document", zap.Error(err))
		render.JSON(log, w, http.StatusInternalServerError, map[string]string{"error": "could not load likes"})
		return
	}
	render.JSON(log, w, http.StatusOK, doc)
}

// maxImportBytes caps an uploaded export. One CSV record can cost many times
// its size in memory, so the cap stays close to what a real library needs.
const maxImportBytes = 8 << 20

// ServeImport returns a handler that reads an uploaded export with parse and
// replaces source's items with the result. A request must send token as a
// bearer token, and an empty token rejects every request. An upload with no
// items is refused so a wrong file cannot empty the source.
func (s *Service) ServeImport(source, token string, parse func(io.Reader) ([]Item, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		log := logging.FromContext(r.Context())
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" || !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			render.JSON(log, w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		items, err := parse(http.MaxBytesReader(w, r.Body, maxImportBytes))
		if err == nil && len(items) == 0 {
			err = errors.New("no five-star items in the upload")
		}
		if err != nil {
			log.Warnw("import rejected", "source", source, zap.Error(err))
			render.JSON(log, w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		count, err := s.Replace(r.Context(), source, items)
		if err != nil {
			log.Errorw("save import", "source", source, zap.Error(err))
			render.JSON(log, w, http.StatusInternalServerError, map[string]string{"error": "could not save import"})
			return
		}
		log.Infow("import done", "source", source, "count", count)
		render.JSON(log, w, http.StatusOK, Result{Source: source, Count: count})
	}
}

// ServeCron starts a refresh in the background and answers 200 at once.
// Source failures, such as AniList rate limits, are logged rather than
// returned.
func (s *Service) ServeCron(w http.ResponseWriter, r *http.Request) {
	log := logging.FromContext(r.Context())
	ctx := context.WithoutCancel(r.Context())
	s.background.Go(func() {
		results, err := s.Refresh(ctx)
		if errors.Is(err, ErrBusy) {
			log.Infow("refresh already running")
			return
		}
		for _, res := range results {
			if res.Error != "" {
				log.Warnw("refresh source failed", "source", res.Source, "error", res.Error)
			}
		}
		log.Infow("refresh done", "results", results)
	})
	render.JSON(log, w, http.StatusOK, map[string]string{"status": "refreshing"})
}
