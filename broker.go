package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	apiRoot     = "https://apiconnect.angelone.in"
	scripURL    = "https://margincalculator.angelbroking.com/OpenAPI_File/files/OpenAPIScripMaster.json"
	wsURL       = "wss://smartapisocket.angelone.in/smart-stream"
	pathLogin   = "/rest/auth/angelbroking/user/v1/loginByPassword"
	pathOrder   = "/rest/secure/angelbroking/order/v1/placeOrder"
	pathBook    = "/rest/secure/angelbroking/order/v1/getOrderBook"
	pathLTP     = "/rest/secure/angelbroking/order/v1/getLtpData"
	pathCandles = "/rest/secure/angelbroking/historical/v1/getCandleData"
)

var (
	jwtToken  string // includes the "Bearer " prefix
	feedToken string
	httpc     = &http.Client{Timeout: 10 * time.Second}
	authMu    sync.RWMutex // guards jwtToken/feedToken: re-login swaps them while other goroutines read

	loginMu      sync.Mutex
	lastLoginTry time.Time
	lastLoginOK  bool
)

func auth() (jwt, feed string) {
	authMu.RLock()
	defer authMu.RUnlock()
	return jwtToken, feedToken
}

// tokenRejected: Angel's session expires daily; AG8001/2/3 = invalid/expired/missing token.
func tokenRejected(out map[string]any, code int) bool {
	return code == 401 || code == 403 || strings.HasPrefix(str(out["errorcode"]), "AG800")
}

// relogin gets a fresh session, at most once a minute; callers racing on the
// same expiry all reuse that one result.
func relogin() bool {
	loginMu.Lock()
	defer loginMu.Unlock()
	if time.Since(lastLoginTry) < time.Minute {
		return lastLoginOK
	}
	lastLoginTry = time.Now()
	err := login()
	lastLoginOK = err == nil
	if err != nil {
		logf("❌ Re-login failed: %v", err)
	} else {
		logf("🔑 Session expired — logged in again")
	}
	return lastLoginOK
}

func apiCall(method, path string, body any) (map[string]any, int, error) {
	out, code, err := apiCallOnce(method, path, body)
	// A rejected token means the request was not executed, so one retry is safe (orders too).
	if path != pathLogin && tokenRejected(out, code) && relogin() {
		return apiCallOnce(method, path, body)
	}
	return out, code, err
}

func apiCallOnce(method, path string, body any) (map[string]any, int, error) {
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, apiRoot+path, rd)
	if err != nil {
		return nil, 0, err
	}
	if jwt, _ := auth(); jwt != "" {
		req.Header.Set("Authorization", jwt)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-UserType", "USER")
	req.Header.Set("X-SourceID", "WEB")
	req.Header.Set("X-ClientLocalIP", "192.168.1.1")
	req.Header.Set("X-ClientPublicIP", "106.193.147.98")
	req.Header.Set("X-MACAddress", "fe80::216e")
	req.Header.Set("X-PrivateKey", apiKey)
	resp, err := httpc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("HTTP %d: bad JSON: %w", resp.StatusCode, err)
	}
	return out, resp.StatusCode, nil
}

func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f
	}
	return 0
}

func str(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// totpNow is RFC 6238 TOTP (SHA-1, 30 s, 6 digits).
func totpNow(secret string, t time.Time) (string, error) {
	s := strings.ToUpper(strings.TrimRight(strings.ReplaceAll(secret, " ", ""), "="))
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
	if err != nil {
		return "", err
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(t.Unix()/30))
	h := hmac.New(sha1.New, key)
	h.Write(msg[:])
	sum := h.Sum(nil)
	o := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[o:o+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", v%1000000), nil
}

func login() error {
	code, err := totpNow(totpSecret, time.Now())
	if err != nil {
		return fmt.Errorf("bad TOTP secret: %w", err)
	}
	out, _, err := apiCall("POST", pathLogin,
		map[string]string{"clientcode": clientID, "password": mpin, "totp": code})
	if err != nil {
		return err
	}
	data, _ := out["data"].(map[string]any)
	if data == nil || str(data["jwtToken"]) == "" {
		return fmt.Errorf("%v", out)
	}
	authMu.Lock()
	jwtToken = "Bearer " + str(data["jwtToken"])
	feedToken = str(data["feedToken"])
	authMu.Unlock()
	return nil
}

type scrip struct {
	Token          string `json:"token"`
	Symbol         string `json:"symbol"`
	Name           string `json:"name"`
	Expiry         string `json:"expiry"`
	Strike         string `json:"strike"`
	ExchSeg        string `json:"exch_seg"`
	InstrumentType string `json:"instrumenttype"`
}

func loadInstruments() error {
	logf("📦 Loading scrip master...")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Get(scripURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var data []scrip
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return err
	}
	today := todayStr()
	opts := map[optKey]inst{}
	type fut struct{ exp, sym, tok string }
	var futs []fut
	spot := ""
	for _, s := range data {
		if s.ExchSeg == "NSE" && s.Symbol == "Nifty 50" {
			spot = s.Token
		}
		if s.ExchSeg != "NFO" || s.Name != "NIFTY" {
			continue
		}
		t, err := time.Parse("02Jan2006", s.Expiry)
		if err != nil {
			continue
		}
		exp := t.Format("2006-01-02")
		if exp < today {
			continue
		}
		switch s.InstrumentType {
		case "OPTIDX":
			strike := int(roundHalfEven(num(s.Strike) / 100))
			if len(s.Symbol) >= 2 {
				opts[optKey{exp, strike, s.Symbol[len(s.Symbol)-2:]}] = inst{s.Symbol, s.Token}
			}
		case "FUTIDX":
			futs = append(futs, fut{exp, s.Symbol, s.Token})
		}
	}
	if spot == "" {
		spot = "99926000"
	}
	spotToken = spot
	optionMap = opts
	if len(futs) > 0 {
		sort.Slice(futs, func(i, j int) bool {
			if futs[i].exp != futs[j].exp {
				return futs[i].exp < futs[j].exp
			}
			return futs[i].sym < futs[j].sym
		})
		futSymbol, futToken = futs[0].sym, futs[0].tok
	}
	logf("✅ Options: %d | VWAP source: %s", len(opts), futSymbol)
	refreshExpiry()
	return nil
}

func refreshExpiry() {
	today := todayStr()
	set := map[string]bool{}
	for k := range optionMap {
		if k.exp >= today {
			set[k.exp] = true
		}
	}
	var available []string
	for d := range set {
		available = append(available, d)
	}
	sort.Strings(available)
	var txt []string
	for i, d := range available {
		if i == 3 {
			break
		}
		txt = append(txt, fmtExp(d))
	}
	availTxt := strings.Join(txt, ", ")

	if expiryOverride != "" && expiryOverride < today {
		logf("⚠️ Override %s has passed — back to AUTO", fmtExp(expiryOverride))
		expiryOverride = ""
	}
	if expiryOverride != "" {
		activeExpiry = expiryOverride
		if !set[expiryOverride] {
			logf("⚠️ No NIFTY options found for %s — check the date. Available: %s", fmtExp(expiryOverride), availTxt)
		} else {
			logf("📅 Expiry → %s (manual override)", fmtExp(activeExpiry))
		}
		return
	}
	activeExpiry = ""
	if len(available) > 0 {
		activeExpiry = available[0]
		logf("📅 Expiry → %s (auto)", fmtExp(activeExpiry))
	} else {
		logf("❌ No upcoming NIFTY expiry found in scrip master")
	}
}

// Broker is what the trading logic needs from the exchange. Tests swap in a fake.
type Broker interface {
	PlaceOrder(symbol, token, side string, qty int) (orderID string) // "" = rejected
	OrderBook() ([]map[string]any, error)
	LTP(symbol, token string) (float64, error)
}

type angelBroker struct{}

var (
	broker Broker = angelBroker{}
	sleep         = time.Sleep // no-op in tests
)

func (angelBroker) PlaceOrder(symbol, token, side string, qty int) string {
	payload := map[string]any{"variety": "NORMAL", "tradingsymbol": symbol, "symboltoken": token,
		"transactiontype": side, "exchange": "NFO", "ordertype": "MARKET",
		"producttype": "INTRADAY", "duration": "DAY", "quantity": qty}
	data, status, err := apiCall("POST", pathOrder, payload)
	if err != nil {
		logf("❌ placeOrder exception → %v", err)
		return ""
	}
	logf("🔍 placeOrder → status=%d | body=%v", status, data)
	if d, _ := data["data"].(map[string]any); data["status"] == true && d != nil && str(d["orderid"]) != "" {
		return str(d["orderid"])
	}
	logf("❌ Order rejected → %v | %v", data["errorcode"], data["message"])
	return ""
}

// placeOrderChunked returns (qty accepted by broker, order ids).
func placeOrderChunked(symbol, token, side string, total int) (int, []string) {
	total = (total / lotSize) * lotSize
	placed, remaining := 0, total
	var ids []string
	for remaining > 0 {
		chunk := min(remaining, qtyFreezeLimit)
		if oid := broker.PlaceOrder(symbol, token, side, chunk); oid != "" {
			placed += chunk
			ids = append(ids, oid)
		}
		remaining -= chunk
		if remaining > 0 {
			sleep(200 * time.Millisecond)
		}
	}
	logf("📊 %s accepted %d/%d qty", side, placed, total)
	return placed, ids
}

// getFill returns (filled qty, avg price, ok). ok=false if it can't be confirmed.
func getFill(ids []string) (int, float64, bool) {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	for try := 0; try < 5; try++ {
		sleep(600 * time.Millisecond)
		book, err := broker.OrderBook()
		if err != nil {
			logf("⚠️ orderBook failed → %v", err)
			continue
		}
		var rows []map[string]any
		for _, m := range book {
			if want[str(m["orderid"])] {
				rows = append(rows, m)
			}
		}
		if len(rows) < len(ids) {
			continue
		}
		done := true
		for _, o := range rows {
			s := strings.ToLower(str(o["status"]))
			if s != "complete" && s != "rejected" && s != "cancelled" {
				done = false
			}
		}
		if !done {
			continue
		}
		qty, val := 0, 0.0
		for _, o := range rows {
			q := int(num(o["filledshares"]))
			qty += q
			val += float64(q) * num(o["averageprice"])
		}
		if qty == 0 {
			return 0, 0, true
		}
		return qty, val / float64(qty), true
	}
	return 0, 0, false
}

func (angelBroker) OrderBook() ([]map[string]any, error) {
	out, _, err := apiCall("GET", pathBook, nil)
	if err != nil {
		return nil, err
	}
	raw, _ := out["data"].([]any)
	book := make([]map[string]any, 0, len(raw))
	for _, o := range raw {
		if m, ok := o.(map[string]any); ok {
			book = append(book, m)
		}
	}
	return book, nil
}

func (angelBroker) LTP(symbol, token string) (float64, error) {
	out, _, err := apiCall("POST", pathLTP,
		map[string]string{"exchange": "NFO", "tradingsymbol": symbol, "symboltoken": token})
	if err != nil {
		return 0, err
	}
	d, _ := out["data"].(map[string]any)
	if d == nil {
		return 0, fmt.Errorf("%v", out["message"])
	}
	return num(d["ltp"]), nil
}

// getCandleData returns rows [ts, o, h, l, c, v] for the last histDays (+ weekends).
func getCandleData(exchange, token string, now time.Time) ([][]any, error) {
	return getCandleRange(exchange, token, now.AddDate(0, 0, -(histDays+4)), now)
}

func getCandleRange(exchange, token string, from, to time.Time) ([][]any, error) {
	params := map[string]string{"exchange": exchange, "symboltoken": token,
		"interval": intervalMap[candleMinutes],
		"fromdate": from.Format("2006-01-02") + " 09:15",
		"todate":   to.Format("2006-01-02 15:04")}
	out, _, err := apiCall("POST", pathCandles, params)
	if err != nil {
		return nil, err
	}
	raw, ok := out["data"].([]any)
	if out["status"] == false || !ok {
		msg := str(out["message"])
		if msg == "" {
			msg = "empty response"
		}
		return nil, errors.New(msg)
	}
	rows := make([][]any, 0, len(raw))
	for _, r := range raw {
		if a, ok := r.([]any); ok && len(a) >= 5 {
			rows = append(rows, a)
		}
	}
	return rows, nil
}

func rowBucket(r []any) (int64, bool) {
	t, err := time.Parse(time.RFC3339, str(r[0]))
	if err != nil {
		return 0, false
	}
	b := t.Unix()
	return b - b%span, true
}

var histRetryWaits = []int{2, 4, 6}

func waitHistGap() {
	if w := histMinGapSec - (nowSec() - histLastCall); w > 0 {
		time.Sleep(time.Duration(w * float64(time.Second)))
	}
}

func seedHistory(force bool) bool {
	if !force && nowSec()-histLastOK < 60 && len(candles) > 0 {
		return true
	}
	var rows [][]any
	now := time.Now()
	for attempt := 0; ; attempt++ {
		waitHistGap()
		now = time.Now()
		histLastCall = nowSec()
		r, err := getCandleData("NSE", spotToken, now)
		if err == nil {
			rows = r
			break
		}
		if attempt < len(histRetryWaits) {
			w := histRetryWaits[attempt]
			logf("⚠️ History fetch failed (%v) — retry %d/%d in %ds", err, attempt+1, len(histRetryWaits), w)
			time.Sleep(time.Duration(w) * time.Second)
		} else {
			logf("❌ History fetch failed after %d tries → %v", attempt+1, err)
			return false
		}
	}
	histLastOK = nowSec()
	cur := bucketKey(now)
	hist := map[int64]Bar{}
	for _, r := range rows {
		b, ok := rowBucket(r)
		if ok && b < cur {
			hist[b] = Bar{b, num(r[1]), num(r[2]), num(r[3]), num(r[4])}
		}
	}
	for _, c := range candles {
		if _, ok := hist[c.Bucket]; !ok {
			hist[c.Bucket] = c
		}
	}
	keys := make([]int64, 0, len(hist))
	for k := range hist {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	if len(keys) > 800 {
		keys = keys[len(keys)-800:]
	}
	candles = candles[:0:0]
	for _, k := range keys {
		candles = append(candles, hist[k])
	}
	logf("📈 Seeded %d historical %dm candles", len(rows), candleMinutes)
	return true
}

func seedFutVolume(force bool) bool {
	if futToken == "" {
		return false
	}
	if !force && nowSec()-futHistLastOK < 60 {
		return true
	}
	waitHistGap()
	now := time.Now()
	histLastCall = nowSec()
	rows, err := getCandleData("NFO", futToken, now)
	if err != nil {
		logf("⚠️ Futures volume history failed (%v) — volume filter uses live ticks only", err)
		return false
	}
	cur := bucketKey(now)
	n := 0
	for _, r := range rows {
		if len(r) < 6 {
			continue
		}
		if b, ok := rowBucket(r); ok && b < cur {
			futVolHist[b] = num(r[5])
			n++
		}
	}
	pruneOldest(futVolHist, 2000)
	futHistLastOK = nowSec()
	if !force {
		logf("📊 Seeded %d futures volume candles (%s)", n, futSymbol)
	}
	return true
}

func pruneOldest(m map[int64]float64, keep int) {
	if len(m) <= keep {
		return
	}
	keys := make([]int64, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	for _, k := range keys[:len(keys)-keep] {
		delete(m, k)
	}
}

var (
	wsMu   sync.Mutex
	wsConn *websocket.Conn
)

func wsSend(v any) error {
	wsMu.Lock()
	defer wsMu.Unlock()
	if wsConn == nil {
		return errors.New("WebSocket not connected")
	}
	wsConn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return wsConn.WriteJSON(v)
}

// wsSubscribe: action 1 = subscribe, 0 = unsubscribe. mode 1 = LTP, 2 = QUOTE.
func wsSubscribe(corr string, action, mode, exch int, token string) error {
	return wsSend(map[string]any{"correlationID": corr, "action": action,
		"params": map[string]any{"mode": mode,
			"tokenList": []map[string]any{{"exchangeType": exch, "tokens": []string{token}}}}})
}

func startWS() { go runWS() }

func closeWS() {
	wsMu.Lock()
	if wsConn != nil {
		wsConn.Close()
		wsConn = nil
	}
	wsMu.Unlock()
}

func runWS() {
	jwt, feed := auth()
	h := http.Header{}
	h.Set("Authorization", jwt)
	h.Set("x-api-key", apiKey)
	h.Set("x-client-code", clientID)
	h.Set("x-feed-token", feed)
	c, _, err := websocket.DefaultDialer.Dial(wsURL, h)
	if err != nil {
		logf("⚠️ WebSocket error: %v", err)
		logf("⚠️ WebSocket closed")
		if errors.Is(err, websocket.ErrBadHandshake) {
			relogin() // expired session; the watchdog's next reconnect uses the new tokens
		}
		return
	}
	wsMu.Lock()
	old := wsConn
	wsConn = c
	wsMu.Unlock()
	if old != nil {
		old.Close()
	}
	onOpen()

	done := make(chan struct{})
	go func() { // heartbeat the server expects every 10 s
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				wsMu.Lock()
				if wsConn == c {
					c.SetWriteDeadline(time.Now().Add(5 * time.Second))
					c.WriteMessage(websocket.TextMessage, []byte("ping"))
				}
				wsMu.Unlock()
			}
		}
	}()
	for {
		mt, msg, err := c.ReadMessage()
		if err != nil {
			wsMu.Lock()
			mine := wsConn == c
			wsMu.Unlock()
			if mine { // not closed by us on purpose
				logf("⚠️ WebSocket error: %v", err)
			}
			break
		}
		if mt == websocket.BinaryMessage {
			onData(msg)
		}
	}
	close(done)
	wsMu.Lock()
	if wsConn == c {
		wsConn = nil
	}
	wsMu.Unlock()
	c.Close()
	logf("⚠️ WebSocket closed")
}

func onOpen() {
	logf("📡 WebSocket connected")
	mu.Lock()
	spot, fut, sym := spotToken, futToken, futSymbol
	posTok := ""
	if position != nil {
		posTok = position.Token
	}
	mu.Unlock()
	err := wsSubscribe("spot", 1, 1, 1, spot)
	if err == nil && fut != "" {
		err = wsSubscribe("fut", 1, 2, 2, fut) // QUOTE → ATP/VWAP + volume
	}
	if err == nil && posTok != "" {
		err = wsSubscribe("opt", 1, 1, 2, posTok)
	}
	if err != nil {
		logf("❌ Subscribe error: %v", err)
		return
	}
	logf("✅ Subscribed: spot + futures (%s)", sym)
}

type tick struct {
	token    string
	ltp      float64
	hasQuote bool
	atp, vol float64
}

// parseTick decodes a SmartAPI V2 binary frame (little-endian).
func parseTick(b []byte) (tick, bool) {
	if len(b) < 51 {
		return tick{}, false
	}
	tok := b[2:27]
	if i := bytes.IndexByte(tok, 0); i >= 0 {
		tok = tok[:i]
	}
	le := binary.LittleEndian
	t := tick{token: string(tok), ltp: float64(int64(le.Uint64(b[43:51])))}
	if (b[0] == 2 || b[0] == 3) && len(b) >= 75 {
		t.hasQuote = true
		t.atp = float64(int64(le.Uint64(b[59:67])))
		t.vol = float64(int64(le.Uint64(b[67:75])))
	}
	return t, true
}

func onData(b []byte) {
	t, ok := parseTick(b)
	if !ok {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			logf("⚠️ on_data: %v", r)
		}
	}()
	px := t.ltp / 100
	lastTick[t.token] = nowSec()
	switch t.token {
	case spotToken:
		niftySpot = px
		updateCandle(px)
	case futToken:
		futLTP = px
		if !t.hasQuote {
			return
		}
		cum, bk := t.vol, bucketKey(time.Now())
		if !futVolHasLast || cum < futVolLast { // first tick / new day
			futVolFirstBkt = bk
			if _, ok := futVolLive[bk]; !ok {
				futVolLive[bk] = 0
			}
		} else {
			futVolLive[bk] += cum - futVolLast
		}
		futVolHasLast, futVolLast = true, cum
		if len(futVolLive) > 2000 {
			pruneOldest(futVolLive, 1000)
		}
		if t.atp != 0 {
			futVWAP = t.atp / 100
		} else {
			c := &vwapCalc
			if c.hasLast && cum > c.lastVol {
				dv := cum - c.lastVol
				c.pv += px * dv
				c.v += dv
				futVWAP = c.pv / c.v
			}
			c.hasLast, c.lastVol = true, cum
		}
	default:
		optLTP[t.token] = px
	}
}

func wsWatchdog() {
	lastReconnect := 0.0
	for {
		time.Sleep(10 * time.Second)
		now := time.Now()
		if !(weekday(now) && tod(now) >= hm(9, 16) && tod(now) <= marketClose) {
			continue
		}
		mu.Lock()
		age := nowSec() - lastTick[spotToken]
		mu.Unlock()
		if age > wsReconnectSec && nowSec()-lastReconnect > wsReconnectSec {
			lastReconnect = nowSec()
			logf("⚠️ No spot tick for %.0fs — reconnecting WebSocket", age)
			closeWS()
			startWS()
		}
	}
}
