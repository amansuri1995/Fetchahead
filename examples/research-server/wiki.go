package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// wiki searches and reads Wikipedia through the MediaWiki Action API. Search
// uses list=search; fetch uses the TextExtracts plain-text extract, so no
// HTML parsing is needed.
type wiki struct {
	api       string
	lang      string
	results   int
	maxChars  int
	hc        *http.Client
	userAgent string
}

type apiError struct {
	Code string `json:"code"`
	Info string `json:"info"`
}

func (w *wiki) Search(ctx context.Context, query string) ([]SearchResult, error) {
	q := url.Values{
		"action":        {"query"},
		"list":          {"search"},
		"srsearch":      {query},
		"srlimit":       {strconv.Itoa(w.results)},
		"srprop":        {""},
		"format":        {"json"},
		"formatversion": {"2"},
	}
	var out struct {
		Query struct {
			Search []struct {
				Title  string `json:"title"`
				PageID int    `json:"pageid"`
			} `json:"search"`
		} `json:"query"`
		Error *apiError `json:"error"`
	}
	if err := w.get(ctx, q, &out); err != nil {
		return nil, err
	}
	if out.Error != nil {
		return nil, errors.New("wikipedia: " + out.Error.Info)
	}
	rs := make([]SearchResult, 0, len(out.Query.Search))
	for _, s := range out.Query.Search {
		rs = append(rs, SearchResult{ID: strconv.Itoa(s.PageID), Title: s.Title, URL: w.articleURL(s.Title)})
	}
	return rs, nil
}

func (w *wiki) Fetch(ctx context.Context, id string) (Document, error) {
	if !validID(id) {
		return Document{}, errors.New("unknown id; pass an id from the search results")
	}
	q := url.Values{
		"action":          {"query"},
		"prop":            {"extracts|info"},
		"explaintext":     {"1"},
		"exsectionformat": {"plain"},
		"inprop":          {"url"},
		"pageids":         {id},
		"format":          {"json"},
		"formatversion":   {"2"},
	}
	var out struct {
		Query struct {
			Pages []struct {
				PageID  int    `json:"pageid"`
				Title   string `json:"title"`
				Extract string `json:"extract"`
				FullURL string `json:"fullurl"`
				Missing bool   `json:"missing"`
			} `json:"pages"`
		} `json:"query"`
		Error *apiError `json:"error"`
	}
	if err := w.get(ctx, q, &out); err != nil {
		return Document{}, err
	}
	if out.Error != nil {
		return Document{}, errors.New("wikipedia: " + out.Error.Info)
	}
	if len(out.Query.Pages) == 0 || out.Query.Pages[0].Missing {
		return Document{}, errors.New("no article with that id")
	}
	p := out.Query.Pages[0]
	u := p.FullURL
	if u == "" {
		u = w.articleURL(p.Title)
	}
	return Document{
		ID:       id,
		Title:    p.Title,
		Text:     truncate(p.Extract, w.maxChars),
		URL:      u,
		Metadata: map[string]string{"source": "wikipedia", "lang": w.lang},
	}, nil
}

// get calls the API and decodes its JSON answer. Errors never include the
// request URL, which holds the query.
func (w *wiki) get(ctx context.Context, q url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.api+"?"+q.Encode(), nil)
	if err != nil {
		return errors.New("bad API address")
	}
	req.Header.Set("User-Agent", w.userAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := w.hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) && ue.Timeout() {
			return errors.New("wikipedia timed out")
		}
		return errors.New("wikipedia unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("wikipedia returned HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out); err != nil {
		return errors.New("unreadable answer from wikipedia")
	}
	return nil
}

func (w *wiki) articleURL(title string) string {
	u := url.URL{Scheme: "https", Host: w.lang + ".wikipedia.org", Path: "/wiki/" + strings.ReplaceAll(title, " ", "_")}
	return u.String()
}

// validID accepts Wikipedia page ids: digits only, so nothing else can reach
// the API through the id.
func validID(id string) bool {
	if id == "" || len(id) > 12 {
		return false
	}
	for _, c := range id {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func truncate(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max]) + "\n\n[truncated]"
}
