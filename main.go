// gscrape — a config-driven web scraper.
//
//	gscrape -config config.devanture.json          # full crawl
//	gscrape -inspect https://site/page             # see what can be extracted from ANY page
//	gscrape -url https://site/page -detail -auto   # scrape one page, zero config
//
// A crawl is a chain of "levels": each level turns pages into a list of links
// (region pages -> mine pages ...). The last level's links are the detail
// pages, from which the "fields" are extracted.
package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/PuerkitoBio/goquery"
	"github.com/xuri/excelize/v2"
	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

// ---------------------------------------------------------------- config

type Config struct {
	Name         string            `json:"name"`
	Output       string            `json:"output"` // .xlsx or .csv
	StartURLs    []string          `json:"start_urls"`
	Levels       []Level           `json:"levels"`
	Fields       []Field           `json:"fields"`
	AutoFields   bool              `json:"auto_fields"` // also grab every "Label: value" pair found
	StopMarkers  []string          `json:"label_stop_markers"`
	KeepFullText bool              `json:"keep_full_text"`
	DelayMS      int               `json:"delay_ms"`
	TimeoutS     int               `json:"timeout_s"`
	Retries      int               `json:"retries"`
	Workers      int               `json:"workers"`
	MaxPages     int               `json:"max_pages"` // pagination safety limit per list
	UserAgent    string            `json:"user_agent"`
	Language     string            `json:"language"`
	Headers      map[string]string `json:"headers"`
}

// Level turns each parent page into child links.
type Level struct {
	Name             string `json:"name"`               // column that stores the label (e.g. "Region")
	LinkSelector     string `json:"link_selector"`      // CSS selector of <a> elements
	LinkTextRegex    string `json:"link_text_regex"`    // keep only links whose text matches
	LabelClosest     string `json:"label_closest"`      // e.g. "tr": look for the label inside the enclosing row
	LabelSelector    string `json:"label_selector"`     // e.g. "td:nth-child(2)"; default = link text
	NextPageSelector string `json:"next_page_selector"` // pagination link
}

// Field describes one output column for detail pages.
// Use ONE of: selector, label, label_block.
type Field struct {
	Name       string   `json:"name"`
	Selector   string   `json:"selector"`    // CSS selector
	Attr       string   `json:"attr"`        // read an attribute instead of text (href, src, content...)
	Multiple   bool     `json:"multiple"`    // join all matches with " | "
	Label      string   `json:"label"`       // "Label: value" in the page text
	LabelBlock string   `json:"label_block"` // text following a heading, until stop_at
	StopAt     []string `json:"stop_at"`
	Regex      string   `json:"regex"`       // keep capture group 1 (or whole match)
	Remove     []string `json:"remove"`      // regexes to delete from the value
	DedupeTail bool     `json:"dedupe_tail"` // "m² m²" -> "m²"
}

func loadConfig(path string) (*Config, error) {
	var c Config
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &c); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if c.Output == "" {
		c.Output = "output.xlsx"
	}
	if c.DelayMS == 0 {
		c.DelayMS = 1000
	}
	if c.TimeoutS == 0 {
		c.TimeoutS = 30
	}
	if c.Retries == 0 {
		c.Retries = 3
	}
	if c.Workers == 0 {
		c.Workers = 1
	}
	if c.MaxPages == 0 {
		c.MaxPages = 50
	}
	if c.UserAgent == "" {
		c.UserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36"
	}
	if c.Language == "" {
		c.Language = "fr-FR,fr;q=0.9,en;q=0.8"
	}
	return &c, nil
}

// ---------------------------------------------------------------- HTTP

type Crawler struct {
	cfg    *Config
	client *http.Client
	mu     sync.Mutex
	last   time.Time
}

func NewCrawler(cfg *Config) *Crawler {
	jar, _ := cookiejar.New(nil)
	return &Crawler{
		cfg:    cfg,
		client: &http.Client{Jar: jar, Timeout: time.Duration(cfg.TimeoutS) * time.Second},
	}
}

// wait enforces the global delay between requests (shared by all workers).
func (c *Crawler) wait() {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := time.Duration(c.cfg.DelayMS) * time.Millisecond
	if s := time.Until(c.last.Add(d)); s > 0 {
		time.Sleep(s)
	}
	c.last = time.Now()
}

type rawPage struct {
	body        []byte
	contentType string
	finalURL    string
}

func (c *Crawler) fetchRaw(u string) (*rawPage, error) {
	var lastErr error
	for attempt := 1; attempt <= c.cfg.Retries; attempt++ {
		c.wait()
		req, err := http.NewRequest("GET", u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", c.cfg.UserAgent)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		req.Header.Set("Accept-Language", c.cfg.Language)
		for k, v := range c.cfg.Headers {
			req.Header.Set(k, v)
		}
		resp, err := c.client.Do(req)
		if err != nil {
			lastErr = err
		} else {
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
			resp.Body.Close()
			switch {
			case rerr != nil:
				lastErr = rerr
			case resp.StatusCode == 429 || resp.StatusCode >= 500:
				lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			case resp.StatusCode >= 400:
				return nil, fmt.Errorf("HTTP %d for %s", resp.StatusCode, u) // no point retrying
			default:
				return &rawPage{body, resp.Header.Get("Content-Type"), resp.Request.URL.String()}, nil
			}
		}
		log.Printf("retry %d/%d %s: %v", attempt, c.cfg.Retries, u, lastErr)
		time.Sleep(time.Duration(attempt) * 2 * time.Second)
	}
	return nil, fmt.Errorf("%s: %w", u, lastErr)
}

var (
	reMetaURL = regexp.MustCompile(`(?i)url\s*=\s*['"]?([^'"\s;]+)`)
	reJSRedir = regexp.MustCompile(`(?i)(?:window\.|document\.)?location(?:\.href)?\s*=\s*['"]([^'"]+)['"]`)
)

// redirectTarget detects <meta http-equiv="refresh"> and tiny JS redirects.
func redirectTarget(doc *goquery.Document, body []byte, base string) string {
	target := ""
	doc.Find("meta[http-equiv]").EachWithBreak(func(_ int, s *goquery.Selection) bool {
		if v, _ := s.Attr("http-equiv"); strings.EqualFold(strings.TrimSpace(v), "refresh") {
			content, _ := s.Attr("content")
			if m := reMetaURL.FindStringSubmatch(content); m != nil {
				target = m[1]
			}
			return false
		}
		return true
	})
	if target == "" && len(body) < 3000 { // only trust JS redirects on near-empty pages
		if m := reJSRedir.FindSubmatch(body); m != nil {
			target = string(m[1])
		}
	}
	if target == "" {
		return ""
	}
	b, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return resolve(b, target)
}

// Get downloads a page, decodes the charset and follows meta/JS redirects.
// It returns the document and the FINAL url (use it to resolve relative links).
func (c *Crawler) Get(u string) (*goquery.Document, string, error) {
	cur := u
	for hop := 0; hop < 5; hop++ {
		p, err := c.fetchRaw(cur)
		if err != nil {
			return nil, "", err
		}
		r, err := charset.NewReader(bytes.NewReader(p.body), p.contentType)
		if err != nil {
			r = bytes.NewReader(p.body)
		}
		doc, err := goquery.NewDocumentFromReader(r)
		if err != nil {
			return nil, "", err
		}
		if next := redirectTarget(doc, p.body, p.finalURL); next != "" && next != cur && next != p.finalURL {
			log.Printf("redirect -> %s", next)
			cur = next
			continue
		}
		return doc, p.finalURL, nil
	}
	return nil, "", fmt.Errorf("too many redirects from %s", u)
}

func resolve(base *url.URL, href string) string {
	href = strings.TrimSpace(href)
	if href == "" || strings.HasPrefix(href, "#") || strings.HasPrefix(strings.ToLower(href), "javascript:") ||
		strings.HasPrefix(strings.ToLower(href), "mailto:") || strings.HasPrefix(strings.ToLower(href), "tel:") {
		return ""
	}
	u, err := base.Parse(href)
	if err != nil {
		return ""
	}
	u.Fragment = ""
	return u.String()
}

// ---------------------------------------------------------------- text helpers

var reSpaces = regexp.MustCompile(`\s+`)

func clean(s string) string { return strings.TrimSpace(reSpaces.ReplaceAllString(s, " ")) }

// textOf returns the visible text with a space between every text node
// (goquery's Text() glues neighbouring elements together).
func textOf(s *goquery.Selection) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
			b.WriteByte(' ')
			return
		}
		if n.Type == html.ElementNode {
			switch n.Data {
			case "script", "style", "noscript", "template":
				return
			}
		}
		for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
			walk(ch)
		}
	}
	for _, n := range s.Nodes {
		walk(n)
	}
	return clean(b.String())
}

// trimJunk strips spaces, pictograms (📍 📞 …) and separators from both ends.
func trimJunk(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.Is(unicode.So, r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Cf, r) || r == '|'
	})
}

var reDupTail = regexp.MustCompile(`^(.*\S)\s+(\S+)\s+(\S+)$`)

func dedupeTail(s string) string {
	if m := reDupTail.FindStringSubmatch(s); m != nil && m[2] == m[3] {
		return m[1] + " " + m[2]
	}
	return s
}

// ---------------------------------------------------------------- extraction

func (c *Crawler) stopAlternation(current string) string {
	var parts []string
	for _, m := range c.cfg.StopMarkers {
		parts = append(parts, regexp.QuoteMeta(m))
	}
	for _, f := range c.cfg.Fields {
		if f.Label != "" && !strings.EqualFold(f.Label, current) {
			parts = append(parts, regexp.QuoteMeta(f.Label)+`\s*:`)
		}
		if f.LabelBlock != "" { // a heading also ends the previous value
			parts = append(parts, regexp.QuoteMeta(f.LabelBlock))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "|")
}

// byLabel finds "Label: value" in the page text; the value ends at the next
// known label / stop marker (or the end of the text).
func (c *Crawler) byLabel(text, label string) string {
	end := `$`
	if alt := c.stopAlternation(label); alt != "" {
		end = `(?:\s+(?:` + alt + `)|$)`
	}
	re, err := regexp.Compile(`(?i)` + regexp.QuoteMeta(label) + `\s*:\s*(.*?)` + end)
	if err != nil {
		return ""
	}
	if m := re.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	return ""
}

func blockAfter(text, heading string, stops []string) string {
	i := strings.Index(text, heading)
	if i < 0 {
		return ""
	}
	rest := text[i+len(heading):]
	cut := len(rest)
	for _, s := range stops {
		if j := strings.Index(rest, s); j >= 0 && j < cut {
			cut = j
		}
	}
	if cut > 3000 {
		cut = 3000
	}
	return rest[:cut]
}

func (c *Crawler) extractField(doc *goquery.Document, text string, f Field) string {
	var out string
	switch {
	case f.Selector != "":
		var vals []string
		doc.Find(f.Selector).Each(func(_ int, s *goquery.Selection) {
			var v string
			if f.Attr != "" {
				v, _ = s.Attr(f.Attr)
			} else {
				v = textOf(s)
			}
			if v = clean(v); v != "" {
				vals = append(vals, v)
			}
		})
		if !f.Multiple && len(vals) > 1 {
			vals = vals[:1]
		}
		out = strings.Join(vals, " | ")
	case f.Label != "":
		out = c.byLabel(text, f.Label)
	case f.LabelBlock != "":
		out = blockAfter(text, f.LabelBlock, f.StopAt)
	}
	if f.Regex != "" {
		if re, err := regexp.Compile(f.Regex); err == nil {
			if m := re.FindStringSubmatch(out); m != nil {
				out = m[len(m)-1]
			} else {
				out = ""
			}
		}
	}
	for _, r := range f.Remove {
		if re, err := regexp.Compile(r); err == nil {
			out = re.ReplaceAllString(out, "")
		}
	}
	out = trimJunk(clean(out))
	if f.DedupeTail {
		out = dedupeTail(out)
	}
	return out
}

var reKV = regexp.MustCompile(`^(.{2,40}?)\s*:\s*(\S.*)$`)

// autoPairs discovers key/value data on ANY page: <dl>, 2-column tables and
// "Label: value" lines.
func autoPairs(doc *goquery.Document) [][2]string {
	var pairs [][2]string
	add := func(k, v string) {
		k, v = trimJunk(clean(k)), trimJunk(clean(v))
		k = strings.TrimSuffix(k, ":")
		if k != "" && v != "" && len(k) <= 40 && len(v) <= 1000 {
			pairs = append(pairs, [2]string{trimJunk(k), v})
		}
	}
	doc.Find("dt").Each(func(_ int, s *goquery.Selection) { add(textOf(s), textOf(s.NextFiltered("dd"))) })
	doc.Find("tr").Each(func(_ int, s *goquery.Selection) {
		cells := s.Children().Filter("th,td")
		if cells.Length() == 2 {
			add(textOf(cells.Eq(0)), textOf(cells.Eq(1)))
		}
	})
	doc.Find("li,p,div,span,td").Each(func(_ int, s *goquery.Selection) {
		if s.Find("div,p,li,table,ul,ol,h1,h2,h3").Length() > 0 {
			return
		}
		if m := reKV.FindStringSubmatch(textOf(s)); m != nil {
			add(m[1], m[2])
		}
	})
	return pairs
}

// ---------------------------------------------------------------- crawl

type Item struct {
	URL    string
	Labels map[string]string
}

func (c *Crawler) levelName(i int) string {
	if n := c.cfg.Levels[i].Name; n != "" {
		return n
	}
	return fmt.Sprintf("Level%d", i+1)
}

func (c *Crawler) collectLinks(parent Item, idx int) []Item {
	lv := c.cfg.Levels[idx]
	var textRe *regexp.Regexp
	if lv.LinkTextRegex != "" {
		textRe = regexp.MustCompile(lv.LinkTextRegex)
	}
	var out []Item
	pageURL := parent.URL
	visited := map[string]bool{}
	for p := 0; p < c.cfg.MaxPages && pageURL != "" && !visited[pageURL]; p++ {
		visited[pageURL] = true
		doc, finalURL, err := c.Get(pageURL)
		if err != nil {
			log.Printf("ERROR %v", err)
			break
		}
		base, _ := url.Parse(finalURL)
		before := len(out)
		doc.Find(lv.LinkSelector).Each(func(_ int, s *goquery.Selection) {
			href, ok := s.Attr("href")
			if !ok {
				return
			}
			abs := resolve(base, href)
			if abs == "" {
				return
			}
			text := textOf(s)
			if textRe != nil && !textRe.MatchString(text) {
				return
			}
			label := text
			if lv.LabelSelector != "" {
				scope := s
				if lv.LabelClosest != "" {
					scope = s.Closest(lv.LabelClosest)
				}
				label = textOf(scope.Find(lv.LabelSelector).First())
			}
			labels := map[string]string{}
			for k, v := range parent.Labels {
				labels[k] = v
			}
			labels[c.levelName(idx)] = label
			out = append(out, Item{abs, labels})
		})
		log.Printf("[level %d] %s -> %d links", idx+1, finalURL, len(out)-before)
		pageURL = ""
		if lv.NextPageSelector != "" {
			if href, ok := doc.Find(lv.NextPageSelector).First().Attr("href"); ok {
				pageURL = resolve(base, href)
			}
		}
	}
	return out
}

func (c *Crawler) discover() []Item {
	var items []Item
	for _, u := range c.cfg.StartURLs {
		items = append(items, Item{u, map[string]string{}})
	}
	for i := range c.cfg.Levels {
		var next []Item
		seen := map[string]bool{}
		for _, it := range items {
			for _, l := range c.collectLinks(it, i) {
				if !seen[l.URL] {
					seen[l.URL] = true
					next = append(next, l)
				}
			}
		}
		log.Printf("level %d (%s): %d unique URLs", i+1, c.levelName(i), len(next))
		items = next
	}
	return items
}

type Record map[string]string

func (c *Crawler) scrapeDetail(it Item) (Record, error) {
	doc, finalURL, err := c.Get(it.URL)
	if err != nil {
		return nil, err
	}
	text := textOf(doc.Find("body"))
	rec := Record{}
	for k, v := range it.Labels {
		rec[k] = v
	}
	for _, f := range c.cfg.Fields {
		rec[f.Name] = c.extractField(doc, text, f)
	}
	if c.cfg.AutoFields {
		rec["Page_Title"] = clean(doc.Find("title").First().Text())
		if d, ok := doc.Find(`meta[name="description"]`).Attr("content"); ok {
			rec["Meta_Description"] = clean(d)
		}
		for _, kv := range autoPairs(doc) {
			if _, exists := rec[kv[0]]; !exists {
				rec[kv[0]] = kv[1]
			}
		}
	}
	rec["Detail_URL"] = finalURL
	rec["Scraped_At"] = time.Now().Format("2006-01-02 15:04:05")
	if c.cfg.KeepFullText {
		rec["Full_Page_Text"] = text
	}
	return rec, nil
}

func (c *Crawler) scrapeAll(items []Item) []Record {
	results := make([]Record, len(items))
	jobs := make(chan int)
	var wg sync.WaitGroup
	var done int
	var dmu sync.Mutex
	for w := 0; w < c.cfg.Workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				rec, err := c.scrapeDetail(items[i])
				dmu.Lock()
				done++
				log.Printf("[%d/%d] %s", done, len(items), items[i].URL)
				dmu.Unlock()
				if err != nil {
					log.Printf("ERROR %v", err)
					continue
				}
				results[i] = rec
			}
		}()
	}
	for i := range items {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	var out []Record
	for _, r := range results {
		if r != nil {
			out = append(out, r)
		}
	}
	return out
}

// ---------------------------------------------------------------- export

func (c *Crawler) columns(recs []Record) []string {
	cols := []string{"Record_ID"}
	seen := map[string]bool{"Record_ID": true, "Detail_URL": true, "Scraped_At": true, "Full_Page_Text": true}
	add := func(n string) {
		if !seen[n] {
			seen[n] = true
			cols = append(cols, n)
		}
	}
	for i := range c.cfg.Levels {
		add(c.levelName(i))
	}
	for _, f := range c.cfg.Fields {
		add(f.Name)
	}
	var extra []string
	have := map[string]bool{}
	for _, r := range recs {
		for k := range r {
			if !seen[k] && !have[k] {
				have[k] = true
				extra = append(extra, k)
			}
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		add(k)
	}
	cols = append(cols, "Detail_URL", "Scraped_At")
	if c.cfg.KeepFullText {
		cols = append(cols, "Full_Page_Text")
	}
	return cols
}

func export(path string, cols []string, recs []Record, groupCol string) error {
	row := func(i int, r Record) []string {
		out := make([]string, len(cols))
		for j, col := range cols {
			if col == "Record_ID" {
				out[j] = fmt.Sprint(i + 1)
			} else {
				out[j] = r[col]
			}
		}
		return out
	}
	if strings.HasSuffix(strings.ToLower(path), ".csv") {
		f, err := os.Create(path)
		if err != nil {
			return err
		}
		defer f.Close()
		f.WriteString("\xEF\xBB\xBF") // BOM so Excel reads UTF-8
		w := csv.NewWriter(f)
		w.Write(cols)
		for i, r := range recs {
			w.Write(row(i, r))
		}
		w.Flush()
		return w.Error()
	}

	x := excelize.NewFile()
	sheet := "Data"
	x.SetSheetName("Sheet1", sheet)
	bold, _ := x.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}})
	widths := make([]int, len(cols))
	put := func(sh string, rowNo int, vals []string, w []int) {
		for j, v := range vals {
			if len(v) > 32000 { // Excel cell limit
				v = v[:32000]
			}
			cell, _ := excelize.CoordinatesToCellName(j+1, rowNo)
			x.SetCellValue(sh, cell, v)
			if w != nil && len([]rune(v)) > w[j] {
				w[j] = len([]rune(v))
			}
		}
	}
	put(sheet, 1, cols, widths)
	for i, r := range recs {
		put(sheet, i+2, row(i, r), widths)
	}
	last, _ := excelize.CoordinatesToCellName(len(cols), 1)
	x.SetCellStyle(sheet, "A1", last, bold)
	x.SetPanes(sheet, &excelize.Panes{Freeze: true, Split: false, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"})
	for j, w := range widths {
		if w > 60 {
			w = 60
		}
		col, _ := excelize.ColumnNumberToName(j + 1)
		x.SetColWidth(sheet, col, col, float64(w+2))
	}

	if groupCol != "" {
		counts := map[string]int{}
		for _, r := range recs {
			counts[r[groupCol]]++
		}
		keys := make([]string, 0, len(counts))
		for k := range counts {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(a, b int) bool { return counts[keys[a]] > counts[keys[b]] })
		x.NewSheet("Summary")
		put("Summary", 1, []string{groupCol, "Count"}, nil)
		for i, k := range keys {
			put("Summary", i+2, []string{k, fmt.Sprint(counts[k])}, nil)
		}
		x.SetColWidth("Summary", "A", "A", 40)
	}
	return x.SaveAs(path)
}

// ---------------------------------------------------------------- inspect

func inspect(c *Crawler, u string) error {
	doc, finalURL, err := c.Get(u)
	if err != nil {
		return err
	}
	fmt.Println("Final URL :", finalURL)
	fmt.Println("<title>   :", clean(doc.Find("title").First().Text()))
	fmt.Println("\n--- headings ---")
	doc.Find("h1,h2,h3").Each(func(_ int, s *goquery.Selection) {
		fmt.Printf("%s: %s\n", goquery.NodeName(s), textOf(s))
	})
	fmt.Println("\n--- key/value pairs found (use as `label` in fields) ---")
	for _, kv := range autoPairs(doc) {
		fmt.Printf("%-30s | %s\n", kv[0], kv[1])
	}
	fmt.Println("\n--- link patterns (use for link_selector) ---")
	pat := map[string]int{}
	ex := map[string]string{}
	base, _ := url.Parse(finalURL)
	doc.Find("a[href]").Each(func(_ int, s *goquery.Selection) {
		h, _ := s.Attr("href")
		if a := resolve(base, h); a != "" {
			p, _ := url.Parse(a)
			key := p.Host + p.Path
			if p.RawQuery != "" {
				key += "?" + regexp.MustCompile(`=[^&]*`).ReplaceAllString(p.RawQuery, "=*")
			}
			pat[key]++
			if _, ok := ex[key]; !ok {
				ex[key] = textOf(s)
			}
		}
	})
	keys := make([]string, 0, len(pat))
	for k := range pat {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return pat[keys[i]] > pat[keys[j]] })
	for i, k := range keys {
		if i >= 25 {
			break
		}
		fmt.Printf("%4d x %-60s e.g. %q\n", pat[k], k, ex[k])
	}
	return nil
}

// ---------------------------------------------------------------- main

func main() {
	cfgPath := flag.String("config", "", "JSON config file")
	oneURL := flag.String("url", "", "start URL (overrides start_urls)")
	out := flag.String("out", "", "output file (.xlsx or .csv)")
	detail := flag.Bool("detail", false, "treat start URLs as detail pages (skip levels)")
	auto := flag.Bool("auto", false, "auto-extract every 'Label: value' pair")
	insp := flag.String("inspect", "", "print what can be extracted from this URL, then exit")
	flag.Parse()

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	if *oneURL != "" {
		cfg.StartURLs = []string{*oneURL}
	}
	if *out != "" {
		cfg.Output = *out
	}
	if *detail {
		cfg.Levels = nil
	}
	if *auto {
		cfg.AutoFields = true
	}
	c := NewCrawler(cfg)

	if *insp != "" {
		if err := inspect(c, *insp); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(cfg.StartURLs) == 0 {
		log.Fatal("no start URL: use -config or -url")
	}
	if len(cfg.Fields) == 0 && !cfg.AutoFields {
		log.Println("no fields configured -> enabling auto_fields")
		cfg.AutoFields = true
	}

	items := c.discover()
	log.Printf("%d detail pages to scrape", len(items))
	recs := c.scrapeAll(items)
	if len(recs) == 0 {
		log.Fatal("nothing scraped")
	}
	group := ""
	if len(cfg.Levels) > 0 {
		group = c.levelName(0)
	}
	if err := export(cfg.Output, c.columns(recs), recs, group); err != nil {
		log.Fatal(err)
	}
	log.Printf("DONE: %d records -> %s", len(recs), cfg.Output)
}
