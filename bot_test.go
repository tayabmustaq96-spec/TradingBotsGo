package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestTOTP(t *testing.T) { // RFC 6238 SHA-1 vectors, last 6 digits
	sec := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" // "12345678901234567890"
	for ts, want := range map[int64]string{59: "287082", 1111111109: "081804", 2000000000: "279037"} {
		got, err := totpNow(sec, time.Unix(ts, 0))
		if err != nil || got != want {
			t.Errorf("t=%d got %s %v want %s", ts, got, err, want)
		}
	}
}

func TestParseTick(t *testing.T) {
	b := make([]byte, 123)
	b[0] = 2
	copy(b[2:], "99926000")
	binary.LittleEndian.PutUint64(b[43:], 2451050)
	binary.LittleEndian.PutUint64(b[59:], 2450000)
	binary.LittleEndian.PutUint64(b[67:], 777)
	tk, ok := parseTick(b)
	if !ok || tk.token != "99926000" || tk.ltp != 2451050 || !tk.hasQuote || tk.atp != 2450000 || tk.vol != 777 {
		t.Fatalf("bad tick %+v", tk)
	}
}

func TestEMAAndATR(t *testing.T) {
	e := emaList([]float64{1, 2, 3, 4}, 3)
	if !isN(e[1]) || e[2] != 2 || e[3] != 3 { // seed = SMA(1,2,3)=2, then 4*.5+2*.5
		t.Fatalf("ema %v", e)
	}
	bars := make([]Bar, 20)
	for i := range bars {
		bars[i] = Bar{int64(i), 100, 110, 100, 105}
	}
	a := atrList(bars)
	if !isN(a[12]) || math.Abs(a[13]-10) > 1e-9 || math.Abs(a[19]-10) > 1e-9 {
		t.Fatalf("atr %v", a)
	}
}

// Break above 100 on strong volume → retest → bullish confirm candle = FIRED on the last bar.
func TestLevelScanFires(t *testing.T) {
	switchOn["F_VOLUME"] = true
	bars := []Bar{
		{0, 95, 99, 94, 98},       // below the level
		{1, 98, 106, 97, 105},     // break: close 105 > 100
		{2, 105, 106, 100.5, 101}, // retest: low within tol, bearish → no confirm yet
		{3, 101, 108, 101, 107},   // bullish, close > prev high → confirm
	}
	atrs := []float64{10, 10, 10, 10}
	vrs := []float64{nan, 2, nan, nan}
	st := levelScan(bars, 0, 100, []string{"CE"}, atrs, vrs)
	if st.stage != "FIRED" || st.fi != 3 || st.side != "CE" || st.rext != 100.5 {
		t.Fatalf("got %+v", st)
	}
	vrs[1] = 1.0 // weak volume → ignored
	if st := levelScan(bars, 0, 100, []string{"CE"}, atrs, vrs); st.stage != "WAIT" || st.note == "" {
		t.Fatalf("weak volume not ignored: %+v", st)
	}
}

func TestPickSL(t *testing.T) {
	if sl := pickSL("CE", []float64{95, 90}, 100, 10); sl != 92 { // 95 too close → ref − 0.8×ATR
		t.Fatalf("CE sl %v", sl)
	}
	if sl := pickSL("PE", []float64{115}, 100, 10); sl != 115 {
		t.Fatalf("PE sl %v", sl)
	}
}

func TestPinRoles(t *testing.T) {
	day = newDayState()
	paperMode = true
	adminPIN, viewerPIN = "1111", "2222"
	srv := httptest.NewServer(newServer())
	defer srv.Close()
	login := func(pin string) (*http.Client, string) {
		jar, _ := cookiejar.New(nil)
		c := &http.Client{Jar: jar}
		r, _ := c.PostForm(srv.URL+"/unlock", url.Values{"pin": {pin}})
		b, _ := io.ReadAll(r.Body)
		return c, string(b)
	}
	role := func(c *http.Client) (int, any) {
		r, _ := c.Get(srv.URL + "/data")
		var d map[string]any
		json.NewDecoder(r.Body).Decode(&d)
		return r.StatusCode, d["role"]
	}

	if c, body := login("1234"); !strings.Contains(body, "Wrong PIN") {
		t.Fatal("wrong PIN accepted")
	} else if code, _ := role(c); code != 401 {
		t.Fatalf("locked /data gave %d", code)
	}

	viewer, _ := login(viewerPIN)
	if code, r := role(viewer); code != 200 || r != roleViewer {
		t.Fatalf("viewer /data gave %d %v", code, r)
	}
	viewer.PostForm(srv.URL+"/toggle_mode", nil)
	viewer.PostForm(srv.URL+"/start", nil)
	if !paperMode || botRunning {
		t.Fatal("viewer was able to change mode / start the bot")
	}
	r, _ := viewer.Post(srv.URL+"/toggle_strategy", "application/json", strings.NewReader(`{"key":"TREND","on":false}`))
	if r.StatusCode != 403 || !switchOn["TREND"] {
		t.Fatalf("viewer strategy toggle gave %d", r.StatusCode)
	}
	// /ask is read-only, so viewers reach the handler (400 = validation ran, not a 403 or redirect)
	r, _ = viewer.Post(srv.URL+"/ask", "application/json", strings.NewReader(`{"q":""}`))
	if r.StatusCode != 400 {
		t.Fatalf("viewer /ask gave %d", r.StatusCode)
	}

	admin, _ := login(adminPIN)
	if code, r := role(admin); code != 200 || r != roleAdmin {
		t.Fatalf("admin /data gave %d %v", code, r)
	}
	admin.PostForm(srv.URL+"/toggle_mode", nil)
	if paperMode {
		t.Fatal("admin could not switch to live")
	}
	paperMode = true
}

func TestLoadDotEnv(t *testing.T) {
	p := t.TempDir() + "/.env"
	os.WriteFile(p, []byte("# note\nT_A=1\nexport T_B=\"two words\"\nT_C='x'\nT_KEEP=fromfile\nbad line\n"), 0o600)
	t.Setenv("T_KEEP", "real")
	if err := loadDotEnv(p); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"T_A": "1", "T_B": "two words", "T_C": "x", "T_KEEP": "real"} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if err := loadDotEnv(t.TempDir() + "/missing"); err != nil {
		t.Fatal("missing .env should be fine")
	}
}
