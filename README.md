# likes

Serves every five-star book, movie, and TV show, anime included, from Goodreads, Letterboxd, Trakt, and AniList as one JSON document.

## Install

```sh
go install go.icco.me/likes@latest
```

Or run the image:

```sh
docker run -p 8080:8080 \
  -e DATABASE_URL=postgres://alice:secret@db:5432/likes \
  -e LETTERBOXD_USERNAME=alice \
  ghcr.io/icco/likes:main
```

## Usage

| Route | Does |
| --- | --- |
| `GET /` | Returns `{"books": [], "movies": [], "tv": []}`, newest first, with an `ETag`. |
| `GET /cron` | Returns 200 at once and refetches every source into Postgres in the background, logging any source that fails. |
| `POST /import/goodreads` | Replaces the books with the five-star rows of an uploaded Goodreads library export. Needs `Authorization: Bearer $GOODREADS_IMPORT_TOKEN`. |

The server also refreshes once at startup. Run `/cron` from cron, for example `curl -fsS https://likes.example.com/cron` hourly.

Each source is enabled by its environment variables:

| Variable | Source | Counts as five stars |
| --- | --- | --- |
| `LETTERBOXD_USERNAME` | Letterboxd RSS feed (movies) | 5.0 |
| `TRAKT_USERNAME`, `TRAKT_CLIENT_ID` | Trakt public ratings (movies, TV) | 10/10, or for a show, rated episodes averaging 9.5+ over at least 3 |
| `ANILIST_USERNAME` | AniList public list (anime films under movies, everything else under TV) | top of the user's score format |
| `GOODREADS_IMPORT_TOKEN` | Goodreads library export, uploaded by hand (books) | My Rating of 5 |

`DATABASE_URL` is required. The server creates its `items` table on startup. `PORT` defaults to `8080`.

Goodreads has no API and [retired its RSS feeds in October 2026](https://www.goodreads.com/blog/show/20-more-rss-feeds), so books change only when a new export is uploaded. Export the library from [My Books, Import and export](https://www.goodreads.com/review/import), then send the file:

```sh
curl -fsS -H "Authorization: Bearer $GOODREADS_IMPORT_TOKEN" \
  --data-binary @goodreads_library_export.csv \
  https://likes.example.com/import/goodreads
```

The response is `{"source": "goodreads", "count": 42}`. A file with no five-star books is refused and the stored books are kept. Uploads are capped at 8 MiB.

## Notes

- Letterboxd blocks scraping the full ratings pages, and its RSS feed holds only the latest diary entries. The Letterboxd source keeps every five-star film it has seen across runs, so history before the first run comes from Trakt.
- A title rated on several sites is listed once, matched on TMDb id or on title and year. Letterboxd wins, then Trakt, then AniList.
- A source that fails keeps its previous items until it next succeeds.
- Trakt needs only an API app's client ID for a public profile. Create one at [trakt.tv/oauth/applications](https://trakt.tv/oauth/applications).
