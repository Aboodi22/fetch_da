# gscrape — config-driven scraper in Go

## Setup (once)
    go mod tidy        # downloads goquery, excelize, x/net
    go build -o gscrape .

## 1. Look at ANY page first (zero config)
    ./gscrape -inspect https://some-site.com/some/page
Prints headings, every "Label: value" pair, and the most common link patterns
(that is where you find your `link_selector` and `label` values).

## 2. Scrape one page, zero config
    ./gscrape -url https://some-site.com/item/12 -detail -auto -out item.csv

## 3. Full crawl with a config
    ./gscrape -config config.devanture.json

### Config in short
- `levels`: chain of list pages. Each level = CSS `link_selector` (+ optional
  `link_text_regex`, `next_page_selector` for pagination, `label_*` to store a
  column such as Region). Last level = detail pages.
- `fields`: columns on detail pages. Use `selector` (CSS), `label` ("Label: value"
  in the text) or `label_block` (text after a heading). Options: `attr`,
  `regex`, `remove`, `dedupe_tail`, `multiple`.
- `auto_fields: true` additionally grabs every key/value pair found on the page.
- Meta-refresh / simple JS redirects are followed automatically (the Devanture
  region links need this).
- `delay_ms`, `workers`, `retries`: politeness and speed. Output `.xlsx` or `.csv`.

To adapt to another site: copy the JSON, change `start_urls`, selectors and field
names. No Go code changes.
