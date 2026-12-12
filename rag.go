// RAG over market news and your own filings / research reports.
//
//	ingest: RSS feeds (RAG_FEEDS) + .txt/.md files in rag_docs/ → chunks → Voyage embeddings → rag_index.json
//	ask:    embed the question → cosine top-k chunks → Claude answers, citing the chunks
//
// Read-only: nothing here touches orders or strategy state.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

const (
	ragIndexPath = "rag_index.json"
	ragDocsDir   = "rag_docs"
	chunkChars   = 800
	chunkOverlap = 100
	ragTopK      = 6
	claudeModel  = "claude-opus-5-5"
)

var defaultFeeds = []string{
	"https://economictimes.indiatimes.com/markets/rssfeeds/1977021501.cms",
	"https://www.moneycontrol.com/rss/marketreports.xml",
}

type Chunk struct {
	ID     string    `json:"id"`
	Source string    `json:"source"` // URL or file path
	Title  string    `json:"title"`
	Date   string    `json:"date,omitempty"`
	Text   string    `json:"text"`
	Vec    []float32 `json:"vec"`
}

var (
	ragMu        sync.Mutex
	ragIndex     []Chunk
	ragLoadedMod time.Time // mtime of rag_index.json when ragIndex was read
	ragHTTP      = &http.Client{Timeout: 60 * time.Second}
	// embedFn is swappable so tests run without the network.
	embedFn = voyageEmbed
)

// chunkText splits on whitespace into ~size-char pieces that overlap by ~overlap chars.
func chunkText(s string, size, overlap int) []string {
	words := strings.Fields(s)
	var out []string
	for start := 0; start < len(words); {
		n, end := 0, start
		for end < len(words) && (n == 0 || n+len(words[end])+1 <= size) {
			n += len(words[end]) + 1
			end++
		}
		out = append(out, strings.Join(words[start:end], " "))
		if end == len(words) {
			break
		}
		// step back ~overlap chars, but always move forward
		back, b := end, 0
		for back > start+1 && b < overlap {
			back--
			b += len(words[back]) + 1
		}
		start = back
	}
	return out
}

func cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}

func topK(q []float32, idx []Chunk, k int) []Chunk {
	type scored struct {
		c Chunk
		s float64
	}
	ss := make([]scored, len(idx))
	for i, c := range idx {
		ss[i] = scored{c, cosine(q, c.Vec)}
	}
	sort.Slice(ss, func(i, j int) bool { return ss[i].s > ss[j].s })
	var out []Chunk
	for i := 0; i < len(ss) && i < k; i++ {
		out = append(out, ss[i].c)
	}
	return out
}

// voyageEmbed calls Voyage AI (no official Go SDK). inputType is "document" or "query".
func voyageEmbed(texts []string, inputType string) ([][]float32, error) {
	key := os.Getenv("VOYAGE_API_KEY")
	if key == "" {
		return nil, fmt.Errorf("set VOYAGE_API_KEY")
	}
	model := os.Getenv("VOYAGE_MODEL")
	if model == "" {
		model = "voyage-3.5"
	}
	var out [][]float32
	for i := 0; i < len(texts); i += 128 { // API batch limit
		batch := texts[i:min(i+128, len(texts))]
		body, _ := json.Marshal(map[string]any{"input": batch, "model": model, "input_type": inputType})
		req, _ := http.NewRequest("POST", "https://api.voyageai.com/v1/embeddings", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := ragHTTP.Do(req)
		if err != nil {
			return nil, err
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("voyage %d: %s", resp.StatusCode, b)
		}
		var r struct {
			Data []struct {
				Embedding []float32 `json:"embedding"`
				Index     int       `json:"index"`
			} `json:"data"`
		}
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, err
		}
		vecs := make([][]float32, len(batch))
		for _, d := range r.Data {
			vecs[d.Index] = d.Embedding
		}
		out = append(out, vecs...)
	}
	return out, nil
}

type rawDoc struct{ source, title, date, text string }

var tagRe = regexp.MustCompile(`<[^>]*>`)

func fetchFeed(url string) ([]rawDoc, error) {
	resp, err := ragHTTP.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	var rss struct {
		Items []struct {
			Title string `xml:"title"`
			Link  string `xml:"link"`
			Desc  string `xml:"description"`
			Date  string `xml:"pubDate"`
		} `xml:"channel>item"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 10<<20)).Decode(&rss); err != nil {
		return nil, fmt.Errorf("%s: %w", url, err)
	}
	var docs []rawDoc
	for _, it := range rss.Items {
		// shortcut: uses the feed's headline + summary only, not the full article; fetch article bodies if answers feel thin
		text := html.UnescapeString(tagRe.ReplaceAllString(it.Title+". "+it.Desc, " "))
		docs = append(docs, rawDoc{it.Link, strings.TrimSpace(it.Title), it.Date, text})
	}
	return docs, nil
}

func readDocsDir(dir string) ([]rawDoc, error) {
	var docs []rawDoc
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		ext := strings.ToLower(filepath.Ext(p))
		if d.IsDir() || (ext != ".txt" && ext != ".md") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		docs = append(docs, rawDoc{p, filepath.Base(p), "", string(b)})
		return nil
	})
	if os.IsNotExist(err) {
		return nil, nil
	}
	return docs, err
}

// loadIndex (re)reads rag_index.json when its mtime differs from the copy in memory,
// so a `rag ingest` run from cron or the shell reaches the live bot without a restart.
func loadIndex() error {
	st, err := os.Stat(ragIndexPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	ragMu.Lock()
	defer ragMu.Unlock()
	if st.ModTime().Equal(ragLoadedMod) {
		return nil
	}
	b, err := os.ReadFile(ragIndexPath)
	if err != nil {
		return err
	}
	var idx []Chunk
	if err := json.Unmarshal(b, &idx); err != nil {
		return err // keep serving the old index rather than an empty one
	}
	ragIndex, ragLoadedMod = idx, st.ModTime()
	return nil
}

// ragIngest chunks every doc and embeds only chunks not already in the index.
func ragIngest(docs []rawDoc) (added int, err error) {
	ragMu.Lock()
	seen := make(map[string]bool, len(ragIndex))
	for _, c := range ragIndex {
		seen[c.ID] = true
	}
	ragMu.Unlock()

	var fresh []Chunk
	for _, d := range docs {
		for _, t := range chunkText(d.text, chunkChars, chunkOverlap) {
			h := sha256.Sum256([]byte(d.source + "\x00" + t))
			id := hex.EncodeToString(h[:8])
			if !seen[id] {
				seen[id] = true
				fresh = append(fresh, Chunk{ID: id, Source: d.source, Title: d.title, Date: d.date, Text: t})
			}
		}
	}
	if len(fresh) == 0 {
		return 0, nil
	}
	texts := make([]string, len(fresh))
	for i, c := range fresh {
		texts[i] = c.Text
	}
	vecs, err := embedFn(texts, "document")
	if err != nil {
		return 0, err
	}
	for i := range fresh {
		fresh[i].Vec = vecs[i]
	}

	ragMu.Lock()
	defer ragMu.Unlock()
	ragIndex = append(ragIndex, fresh...)
	b, err := json.Marshal(ragIndex)
	if err != nil {
		return 0, err
	}
	tmp := ragIndexPath + ".tmp" // write-then-rename so a crash can't leave a half-written index
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return 0, err
	}
	return len(fresh), os.Rename(tmp, ragIndexPath)
}

func ragRetrieve(question string) ([]Chunk, error) {
	if err := loadIndex(); err != nil {
		logf("⚠️ RAG index reload failed, using the copy in memory: %v", err)
	}
	q, err := embedFn([]string{question}, "query")
	if err != nil {
		return nil, err
	}
	ragMu.Lock()
	defer ragMu.Unlock()
	if len(ragIndex) == 0 {
		return nil, fmt.Errorf("index is empty — run `niftyalgo rag ingest` first")
	}
	return topK(q[0], ragIndex, ragTopK), nil
}

// ragSystemPrompt sets the house style. Answers render as plain text on the dashboard and CLI, so no markdown.
const ragSystemPrompt = `You are a research analyst writing briefing notes for a professional Indian equity and index-options trader.
Answer only from the provided search results (market news, company filings, research reports).

Write in a formal, neutral, concise register, as in an institutional research note. No casual phrasing, no exclamations, no emojis, no first person.

Plain text only: no markdown, no asterisks, no "#" headings. Use this layout, with each heading on its own line:

Summary
One or two sentences that directly answer the question.

Key points
- Each a factual point drawn from the sources, with dates and figures where given.

Market context
Only if the sources contain relevant broader market information; otherwise omit this section.

Coverage note
Only if the sources do not fully answer the question: state precisely what is missing. Otherwise omit this section.

If nothing in the sources is relevant, reply with only the Summary, stating that the indexed sources contain no information on the subject.
Never speculate beyond the sources, and never give buy, sell or hold recommendations or price targets.`

// ragAsk retrieves context and has Claude answer with citations. Returns the answer and cited sources.
func ragAsk(ctx context.Context, question string) (string, []string, error) {
	hits, err := ragRetrieve(question)
	if err != nil {
		return "", nil, err
	}
	blocks := make([]anthropic.BetaContentBlockParamUnion, 0, len(hits)+1)
	for _, c := range hits {
		title := c.Title
		if c.Date != "" {
			title += " (" + c.Date + ")"
		}
		blocks = append(blocks, anthropic.BetaContentBlockParamUnion{OfSearchResult: &anthropic.BetaSearchResultBlockParam{
			Source:    c.Source,
			Title:     title,
			Content:   []anthropic.BetaTextBlockParam{{Text: c.Text}},
			Citations: anthropic.BetaCitationsConfigParam{Enabled: anthropic.Bool(true)},
		}})
	}
	blocks = append(blocks, anthropic.NewBetaTextBlock(question))

	client := anthropic.NewClient() // ANTHROPIC_API_KEY or `ant auth login`
	resp, err := client.Beta.Messages.New(ctx, anthropic.BetaMessageNewParams{
		Model:     claudeModel,
		MaxTokens: 4000,
		System:    []anthropic.BetaTextBlockParam{{Text: ragSystemPrompt}},
		Messages:  []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(blocks...)},
		Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
		Betas:     []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
	})
	if err != nil {
		return "", nil, err
	}
	if resp.StopReason == anthropic.BetaStopReasonRefusal {
		return "", nil, fmt.Errorf("Claude declined to answer")
	}
	var sb strings.Builder
	var sources []string
	seen := map[string]bool{}
	for _, b := range resp.Content {
		if t, ok := b.AsAny().(anthropic.BetaTextBlock); ok {
			sb.WriteString(t.Text)
			for _, c := range t.Citations {
				if c.Source != "" && !seen[c.Source] {
					seen[c.Source] = true
					sources = append(sources, c.Source)
				}
			}
		}
	}
	return sb.String(), sources, nil
}

func ragCmd(args []string) int {
	if err := loadDotEnv(".env"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := loadIndex(); err != nil {
		fmt.Fprintln(os.Stderr, "reading index:", err)
		return 1
	}
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: niftyalgo rag ingest | niftyalgo rag ask \"question\"")
		return 2
	}
	switch args[0] {
	case "ingest":
		feeds := defaultFeeds
		if v := strings.TrimSpace(os.Getenv("RAG_FEEDS")); v != "" {
			feeds = strings.Split(v, ",")
		}
		var docs []rawDoc
		for _, f := range feeds {
			d, err := fetchFeed(strings.TrimSpace(f))
			if err != nil {
				fmt.Fprintln(os.Stderr, "skip feed:", err) // one dead feed shouldn't stop the rest
				continue
			}
			docs = append(docs, d...)
		}
		local, err := readDocsDir(ragDocsDir)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		docs = append(docs, local...)
		n, err := ragIngest(docs)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Printf("%d docs → %d new chunks embedded (%d total)\n", len(docs), n, len(ragIndex))
	case "ask":
		q := strings.TrimSpace(strings.Join(args[1:], " "))
		if q == "" {
			fmt.Fprintln(os.Stderr, "usage: niftyalgo rag ask \"question\"")
			return 2
		}
		ans, src, err := ragAsk(context.Background(), q)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println(ans)
		for _, s := range src {
			fmt.Println("  -", s)
		}
	default:
		fmt.Fprintln(os.Stderr, "unknown rag command:", args[0])
		return 2
	}
	return 0
}

// askHandler: POST /ask {"q": "..."} → {"answer", "sources"}. Read-only, so viewers may use it.
func askHandler(w http.ResponseWriter, r *http.Request) {
	q, _ := reqBody(r)["q"].(string)
	q = strings.TrimSpace(q)
	if q == "" || len(q) > 500 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Please type a question (up to 500 characters)."})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	ans, src, err := ragAsk(ctx, q)
	if err != nil {
		logf("❌ /ask: %v", err) // full detail for the admin in Live Logs; users get a plain message
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "Research isn't available right now. Please try again shortly."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "answer": ans, "sources": src})
}
