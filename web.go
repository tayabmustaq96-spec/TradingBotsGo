package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/dashboard.html
var dashboardTpl string

//go:embed web/pin.html
var pinTpl string

var dashboardHTML = strings.NewReplacer(
	"__IDLE_MS__", strconv.Itoa(idleTimeoutSec*1000),
	"__MA__", ma,
	"__EF__", strconv.Itoa(emaFast),
	"__ES__", strconv.Itoa(emaSlow)).Replace(dashboardTpl)

const cookieName = "nifty_v2_bot_session"

type webSess struct {
	unlocked, idleLocked bool
	role                 string
	lastActive           float64
}

const (
	roleAdmin  = "admin"
	roleViewer = "viewer"
)

type roleCtxKey struct{}

func roleOf(r *http.Request) string { s, _ := r.Context().Value(roleCtxKey{}).(string); return s }

// viewerAllowedPOST: the only POSTs a view-only session may make.
var viewerAllowedPOST = map[string]bool{"/lock": true, "/ping": true, "/ask": true}

var (
	sessMu       sync.Mutex
	sessions     = map[string]*webSess{}
	pinFailCount int
	pinFailUntil float64
)

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// getSess returns the caller's session; with create, makes one (and sets the cookie).
func getSess(w http.ResponseWriter, r *http.Request, create bool) *webSess {
	if c, err := r.Cookie(cookieName); err == nil {
		if s := sessions[c.Value]; s != nil {
			return s
		}
	}
	if !create {
		return nil
	}
	id := randHex(32)
	s := &webSess{}
	sessions[id] = s
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: id, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
	return s
}

func pinPage(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, strings.Replace(pinTpl, "__ERR__", msg, 1))
}

func toHome(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/", http.StatusFound) }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func requirePin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/unlock" && r.Method == http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		sessMu.Lock()
		s := getSess(w, r, false)
		now := nowSec()
		if s != nil && s.unlocked {
			if now-s.lastActive <= idleTimeoutSec {
				if r.URL.Path != "/data" && r.URL.Query().Get("idle") == "" {
					s.lastActive = now
				}
				role := s.role
				sessMu.Unlock()
				if role != roleAdmin && r.Method == http.MethodPost && !viewerAllowedPOST[r.URL.Path] {
					denyViewer(w, r)
					return
				}
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), roleCtxKey{}, role)))
				return
			}
			*s = webSess{idleLocked: true}
		}
		switch {
		case r.URL.Path == "/data":
			sessMu.Unlock()
			writeJSON(w, http.StatusUnauthorized, map[string]bool{"locked": true})
		case r.Method == http.MethodPost:
			sessMu.Unlock()
			toHome(w, r)
		default:
			idle := s != nil && s.idleLocked
			if s != nil {
				s.idleLocked = false
			}
			sessMu.Unlock()
			if idle {
				pinPage(w, fmt.Sprintf("Locked after %d min of inactivity", idleTimeoutSec/60))
			} else {
				pinPage(w, "")
			}
		}
	})
}

func denyViewer(w http.ResponseWriter, r *http.Request) {
	logf("🚫 View-only dashboard tried %s — blocked", r.URL.Path)
	if r.URL.Path == "/toggle_strategy" || r.URL.Path == "/set_param" {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "view-only access"})
		return
	}
	toHome(w, r)
}

func unlockHandler(w http.ResponseWriter, r *http.Request) {
	sessMu.Lock()
	defer sessMu.Unlock()
	now := nowSec()
	if now < pinFailUntil {
		pinPage(w, fmt.Sprintf("Too many attempts — wait %ds", int(pinFailUntil-now)))
		return
	}
	pin := []byte(r.FormValue("pin"))
	isAdmin := subtle.ConstantTimeCompare(pin, []byte(adminPIN)) == 1
	isViewer := subtle.ConstantTimeCompare(pin, []byte(viewerPIN)) == 1
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	if isAdmin || isViewer {
		role := roleViewer
		if isAdmin {
			role = roleAdmin
		}
		pinFailCount = 0
		s := getSess(w, r, true)
		*s = webSess{unlocked: true, role: role, lastActive: nowSec()}
		logf("🔓 Dashboard unlocked (%s) from %s", role, ip)
		toHome(w, r)
		return
	}
	pinFailCount++
	logf("⚠️ Wrong dashboard PIN from %s (%d/%d)", ip, pinFailCount, pinMaxTries)
	if pinFailCount >= pinMaxTries {
		pinFailCount = 0
		pinFailUntil = now + pinLockoutSec
		pinPage(w, fmt.Sprintf("Too many attempts — locked for %ds", pinLockoutSec))
		return
	}
	pinPage(w, "Wrong PIN")
}

func lockHandler(w http.ResponseWriter, r *http.Request) {
	sessMu.Lock()
	if s := getSess(w, r, false); s != nil {
		*s = webSess{}
	}
	sessMu.Unlock()
	toHome(w, r)
}

func dataHandler(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	defer mu.Unlock()

	var pos, tradeSL any
	if p := position; p != nil {
		px := optLTP[p.Token]
		var mtm any
		if px != 0 {
			mtm = round2((px - p.Entry) * float64(p.Qty))
		}
		pos = map[string]any{
			"planned_loss": p.PlannedLoss, "backstop": p.Backstop, "side": p.Side, "symbol": p.Symbol,
			"token": p.Token, "entry": p.Entry, "qty": p.Qty, "reason": p.Reason, "setup": p.Setup,
			"time": p.Time, "t0": p.T0, "entry_spot": p.EntrySpot, "sl_spot": p.SLSpot, "sl_pts": p.SLPts,
			"peak": p.Peak, "peak_move": p.PeakMove, "be_on": p.BEOn, "stage2": p.Stage2, "tgt_on": p.TgtOn,
			"tgt_logged": opt(p.TgtLogged), "trail_gap": opt(p.TrailGap), "trail_stop": opt(p.TrailStop),
			"exit_failed": p.ExitFailed, "level": opt(p.Level), "ltp": optPx(px), "mtm": mtm,
		}
		tradeSL = p.Backstop
	}
	lf, ls := liveEMAs()
	if isN(lf) || isN(ls) {
		lf, ls = emaFastVal, emaSlowVal
	}
	rel := relation
	if !isN(lf) && !isN(ls) {
		if lf > ls {
			rel = "CE"
		} else if lf < ls {
			rel = "PE"
		}
	}
	var relOut, crossOut, futSym any
	if rel != "" {
		relOut = rel
	}
	if lastCross != "" {
		crossOut = lastCross
	}
	if futSymbol != "" {
		futSym = futSymbol
	}
	var spotAge any
	if t, ok := lastTick[spotToken]; ok {
		spotAge = nowSec() - t
	}
	expTxt := fmtExp(activeExpiry) + " (auto)"
	if expiryOverride != "" {
		expTxt = fmtExp(activeExpiry) + " (manual)"
	}
	switches := []map[string]any{}
	for _, s := range switchDefs {
		switches = append(switches, map[string]any{"key": s.key, "label": s.label, "group": s.group, "on": switchOn[s.key]})
	}
	params := []map[string]any{}
	for _, p := range paramDefs {
		params = append(params, map[string]any{"key": p.key, "label": p.label, "value": *p.ptr,
			"min": p.lo, "max": p.hi, "step": p.step})
	}
	logMu.Lock()
	lg := append([]string{}, logs[max(0, len(logs)-100):]...)
	logMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"role": roleOf(r), "logs": lg, "pnl": day.pnl, "running": botRunning, "paper": paperMode,
		"spot": optPx(niftySpot), "fut": optPx(futLTP), "vwap": optPx(futVWAP), "fut_symbol": futSym,
		"spot_age": spotAge, "ema_fast": opt(lf), "ema_slow": opt(ls), "relation": relOut,
		"atr": opt(atrVal), "adx": opt(adxVal), "adx_min": adxMin,
		"vol_ratio": opt(volRatioVal), "vol_mult": volMult, "max_sl": math.Round(maxSLPts()*10) / 10,
		"or_high": opt(day.orHigh), "or_low": opt(day.orLow), "pdh": opt(day.pdh), "pdl": opt(day.pdl),
		"levels":     day.levelsView,
		"last_cross": crossOut, "phase": day.phase, "trades_today": day.trades,
		"max_trades": maxTradesDay, "losses": day.losses, "max_losses": maxLossesDay,
		"consec": day.consec, "max_consec": maxConsecLosses,
		"position": pos, "trade_sl": tradeSL,
		"be": beTrigger, "tgt": targetPoints, "trail": targetTrail, "basis": pointsBasis,
		"expiry": expTxt, "history": tradeHistory,
		"switches": switches, "params": params,
	})
}

func reqBody(r *http.Request) map[string]any {
	body := map[string]any{}
	if strings.Contains(r.Header.Get("Content-Type"), "json") {
		json.NewDecoder(r.Body).Decode(&body)
	}
	if len(body) == 0 {
		r.ParseForm()
		for k, v := range r.PostForm {
			if len(v) > 0 {
				body[k] = v[0]
			}
		}
	}
	return body
}

func toggleStrategyHandler(w http.ResponseWriter, r *http.Request) {
	body := reqBody(r)
	mu.Lock()
	defer mu.Unlock()
	key := str(body["key"])
	cur, ok := switchOn[key]
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "unknown switch"})
		return
	}
	on := !cur
	if v, has := body["on"]; has && v != nil {
		s := strings.ToLower(str(v))
		on = s == "1" || s == "true" || s == "on" || s == "yes"
	}
	switchOn[key] = on
	saveSettings()
	extra := ""
	setupOf := map[string]string{"SR_PDHL": "SR", "SR_INTRADAY": "SR"}[key]
	if !on && position != nil && (position.Setup == key || (setupOf != "" && position.Setup == setupOf)) {
		extra = " (open trade is still managed to its exit)"
	}
	logf("%s %s%s", pick(on, "🟩 ON ", "⬜ OFF"), switchLabel[key], extra)
	if position == nil {
		setIdlePhase()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "key": key, "on": on})
}

func setParamHandler(w http.ResponseWriter, r *http.Request) {
	body := reqBody(r)
	mu.Lock()
	defer mu.Unlock()
	key := str(body["key"])
	var spec *paramDef
	for i := range paramDefs {
		if paramDefs[i].key == key {
			spec = &paramDefs[i]
		}
	}
	if spec == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "unknown parameter"})
		return
	}
	var v float64
	var err error
	switch x := body["value"].(type) {
	case float64:
		v = x
	case string:
		v, err = strconv.ParseFloat(strings.TrimSpace(x), 64)
	default:
		err = fmt.Errorf("not a number")
	}
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "not a number"})
		return
	}
	v = math.Min(math.Max(v, spec.lo), spec.hi)
	if spec.step == math.Trunc(spec.step) {
		v = roundHalfEven(v)
	} else {
		v = math.Round(v*100) / 100
	}
	*spec.ptr = v
	saveSettings()
	logf("🎚 %s → %g", spec.label, v)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "key": key, "value": v})
}

func action(fn func(r *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		mu.Lock()
		fn(r)
		mu.Unlock()
		toHome(w, r)
	}
}

func newServer() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, dashboardHTML)
	})
	m.HandleFunc("GET /data", dataHandler)
	m.HandleFunc("POST /unlock", unlockHandler)
	m.HandleFunc("POST /ping", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	m.HandleFunc("POST /lock", lockHandler)
	m.HandleFunc("POST /toggle_strategy", toggleStrategyHandler)
	m.HandleFunc("POST /set_param", setParamHandler)
	m.HandleFunc("POST /ask", askHandler)
	m.HandleFunc("POST /start", action(func(*http.Request) {
		botRunning = true
		day.autoStarted = true
		logf("🚀 Started — %s", pick(paperMode, "PAPER", "LIVE"))
	}))
	m.HandleFunc("POST /stop", action(func(*http.Request) {
		botRunning = false
		day.autoStarted = true
		logf("🛑 Stopped (no new entries; open position still managed)")
	}))
	m.HandleFunc("POST /exit_now", action(func(*http.Request) { manualExitReq = true }))
	m.HandleFunc("POST /manual_entry", action(func(*http.Request) { manualEntryReq = true }))
	m.HandleFunc("POST /reset_day", action(func(*http.Request) {
		if position != nil {
			logf("⚠️ Close the position before resetting")
		} else {
			resetReq = true
		}
	}))
	m.HandleFunc("POST /set_expiry", action(func(r *http.Request) {
		val := strings.ToUpper(strings.TrimSpace(r.FormValue("expiry")))
		if val == "" {
			expiryOverride = ""
		} else {
			t, err := time.Parse("2Jan06", val)
			if err != nil {
				logf("❌ Bad expiry '%s' — use DDMMMYY e.g. 13OCT26, or leave empty for auto", val)
				return
			}
			expiryOverride = t.Format("2006-01-02")
		}
		refreshExpiry()
		if position != nil {
			logf("ℹ️ Open position %s keeps its expiry; new trades use %s", position.Symbol, fmtExp(activeExpiry))
		}
	}))
	m.HandleFunc("POST /toggle_mode", action(func(*http.Request) {
		if position != nil {
			logf("⚠️ Cannot switch mode while a trade is open")
			return
		}
		paperMode = !paperMode
		logf("%s MODE activated", pick(paperMode, "📋 PAPER", "💰 LIVE"))
	}))
	return requirePin(m)
}
