package sources

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"go.icco.me/likes/lib/likes"
)

// goodreadsBookURL prefixes a book id to make its Goodreads page.
const goodreadsBookURL = "https://www.goodreads.com/book/show/"

// maxGoodreadsBooks caps the books read from one export, so an upload cannot
// grow the parsed list without bound.
const maxGoodreadsBooks = 100_000

// Goodreads lists the books from the last uploaded library export. It has no
// Fetch because Goodreads retired its feeds and API.
func Goodreads() likes.Source {
	return likes.Source{Name: "goodreads", Kind: likes.Books}
}

// GoodreadsExport reads a Goodreads library export, the CSV from My Books >
// Import and export, and returns the books rated five stars.
func GoodreadsExport(r io.Reader) ([]likes.Item, error) {
	cr := csv.NewReader(r)
	header, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("read goodreads export header: %w", err)
	}
	cols := map[string]int{}
	for i, name := range header {
		cols[name] = i
	}
	for _, name := range []string{"Title", "My Rating"} {
		if _, ok := cols[name]; !ok {
			return nil, fmt.Errorf("goodreads export has no %q column", name)
		}
	}

	var items []likes.Item
	for {
		row, err := cr.Read()
		if errors.Is(err, io.EOF) {
			return items, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read goodreads export: %w", err)
		}
		field := func(name string) string {
			i, ok := cols[name]
			if !ok {
				return ""
			}
			return strings.TrimSpace(row[i])
		}
		if rating, err := strconv.ParseFloat(field("My Rating"), 64); err != nil || rating < 5 {
			continue
		}
		if len(items) == maxGoodreadsBooks {
			return nil, fmt.Errorf("goodreads export has more than %d five-star books", maxGoodreadsBooks)
		}
		item := likes.Item{
			Title:  field("Title"),
			Author: strings.Join(strings.Fields(field("Author")), " "),
			Source: "goodreads",
		}
		if id := field("Book Id"); id != "" {
			item.URL = goodreadsBookURL + id
		}
		if item.Year, _ = strconv.Atoi(field("Original Publication Year")); item.Year == 0 {
			item.Year, _ = strconv.Atoi(field("Year Published"))
		}
		if d, err := time.Parse("2006/01/02", field("Date Read")); err == nil {
			item.Date = &d
		}
		items = append(items, item)
	}
}
