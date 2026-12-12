package main

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// Every function in this file expects mu to be held by the caller.

func roundHalfEven(x float64) float64 { return math.RoundToEven(x) }

func nans(n int) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = nan
	}
	return out
}

func bucketKey(now time.Time) int64 {
	s := now.Unix()
	return s - s%span
}

func bucketTime(b int64) time.Time { return time.Unix(b, 0) }
func bucketDate(b int64) string    { return bucketTime(b).Format("2006-01-02") }

func updateCandle(px float64) {
	now := clock()
	if t := tod(now); t < marketOpen || t > marketClose {
		return
	}
	b := bucketKey(now)
	if n := len(candles); n == 0 || candles[n-1].Bucket != b {
		candles = append(candles, Bar{b, px, px, px, px})
		if len(candles) > 800 {
			candles = candles[1:]
		}
		return
	}
	c := &candles[len(candles)-1]
	c.High = math.Max(c.High, px)
	c.Low = math.Min(c.Low, px)
	c.Close = px
}

func closedBars() []Bar {
	cur := bucketKey(clock())
	var out []Bar
	for _, b := range candles {
		if b.Bucket < cur {
			out = append(out, b)
		}
	}
	return out
}

func closesOf(bars []Bar) []float64 {
	out := make([]float64, len(bars))
	for i, b := range bars {
		out[i] = b.Close
	}
	return out
}

func emaList(values []float64, period int) []float64 {
	out := nans(len(values))
	if len(values) < period {
		return out
	}
	k := 2 / float64(period+1)
	e := 0.0
	for _, v := range values[:period] {
		e += v
	}
	e /= float64(period)
	out[period-1] = e
	for i := period; i < len(values); i++ {
		e = values[i]*k + e*(1-k)
		out[i] = e
	}
	return out
}

// emaFrom is the EMA of a series that starts with NaN values (EMA of an EMA).
func emaFrom(series []float64, period int) []float64 {
	out := nans(len(series))
	for i, v := range series {
		if !isN(v) {
			copy(out[i:], emaList(series[i:], period))
			break
		}
	}
	return out
}

// maList is TEMA = 3×EMA1 − 3×EMA2 + EMA3, or plain EMA when maType = "EMA".
func maList(values []float64, period int) []float64 {
	e1 := emaList(values, period)
	if maType != "TEMA" {
		return e1
	}
	e2 := emaFrom(e1, period)
	e3 := emaFrom(e2, period)
	out := make([]float64, len(e1))
	for i := range e1 {
		out[i] = 3*e1[i] - 3*e2[i] + e3[i] // NaN propagates
	}
	return out
}

func trueRange(b, prev Bar) float64 {
	return math.Max(b.High-b.Low, math.Max(math.Abs(b.High-prev.Close), math.Abs(b.Low-prev.Close)))
}

func atrList(bars []Bar) []float64 {
	n := atrPeriod
	out := nans(len(bars))
	sum := 0.0
	for i, b := range bars {
		tr := b.High - b.Low
		if i > 0 {
			tr = trueRange(b, bars[i-1])
		}
		sum += tr
		if i == n-1 {
			out[i] = sum / float64(n)
		} else if i >= n {
			out[i] = (out[i-1]*float64(n-1) + tr) / float64(n)
		}
	}
	return out
}

func adxList(bars []Bar) []float64 {
	n, L := adxPeriod, len(bars)
	out := nans(L)
	if L < 2*n+1 {
		return out
	}
	tr, pdm, ndm := make([]float64, L), make([]float64, L), make([]float64, L)
	for i := 1; i < L; i++ {
		up, dn := bars[i].High-bars[i-1].High, bars[i-1].Low-bars[i].Low
		if up > dn && up > 0 {
			pdm[i] = up
		}
		if dn > up && dn > 0 {
			ndm[i] = dn
		}
		tr[i] = trueRange(bars[i], bars[i-1])
	}
	var a, p, m float64
	for i := 1; i <= n; i++ {
		a, p, m = a+tr[i], p+pdm[i], m+ndm[i]
	}
	fn := float64(n)
	var dxs []float64
	adx := 0.0
	for i := n; i < L; i++ {
		if i > n {
			a, p, m = a-a/fn+tr[i], p-p/fn+pdm[i], m-m/fn+ndm[i]
		}
		pdi, ndi, dx := 0.0, 0.0, 0.0
		if a != 0 {
			pdi, ndi = 100*p/a, 100*m/a
		}
		if pdi+ndi != 0 {
			dx = 100 * math.Abs(pdi-ndi) / (pdi + ndi)
		}
		dxs = append(dxs, dx)
		if len(dxs) == n {
			for _, d := range dxs {
				adx += d
			}
			adx /= fn
			out[i] = adx
		} else if len(dxs) > n {
			adx = (adx*(fn-1) + dx) / fn
			out[i] = adx
		}
	}
	return out
}

// crossAt: "CE" = fast crossed above slow on bar i, "PE" = crossed below.
func crossAt(f, s []float64, i int) string {
	if i < 1 || isN(f[i]) || isN(s[i]) || isN(f[i-1]) || isN(s[i-1]) {
		return ""
	}
	d0, d1 := f[i-1]-s[i-1], f[i]-s[i]
	if d0 <= 0 && 0 < d1 {
		return "CE"
	}
	if d0 >= 0 && 0 > d1 {
		return "PE"
	}
	return ""
}

// liveEMAs: fast/slow MA including the candle still forming.
func liveEMAs() (float64, float64) {
	if len(candles) == 0 {
		return nan, nan
	}
	c := closesOf(candles)
	f, s := maList(c, emaFast), maList(c, emaSlow)
	return f[len(f)-1], s[len(s)-1]
}

func gapThreshold() float64 {
	if gapATRMult != 0 && atrVal > 0 {
		return gapATRMult * atrVal
	}
	return minEMAGap
}

// maxSLPts: widest SL allowed (spot points), scales with ATR.
func maxSLPts() float64 { return math.Max(maxSLPoints, maxSLATR*or0(atrVal)) }

// vwapOK returns (ok, known).
func vwapOK(side string) (bool, bool) {
	if futVWAP == 0 || futLTP == 0 {
		return false, false
	}
	if side == "CE" {
		return futLTP > futVWAP, true
	}
	return futLTP < futVWAP, true
}

func vwapTxt(side string) string {
	if futLTP == 0 || futVWAP == 0 {
		return ""
	}
	op := "<"
	if side == "CE" {
		op = ">"
	}
	return fmt.Sprintf(" | fut %.2f %s VWAP %.2f", futLTP, op, futVWAP)
}

func pick(ce bool, a, b string) string {
	if ce {
		return a
	}
	return b
}

// pickSL: closest structure level on the correct side of ref, never closer than minSLATR × ATR.
func pickSL(side string, levels []float64, ref, atr float64) float64 {
	if side == "CE" {
		sl, found := 0.0, false
		for _, x := range levels {
			if !isN(x) && x < ref && (!found || x > sl) {
				sl, found = x, true
			}
		}
		if !found {
			sl = ref - atr
		}
		return math.Min(sl, ref-minSLATR*atr)
	}
	sl, found := 0.0, false
	for _, x := range levels {
		if !isN(x) && x > ref && (!found || x < sl) {
			sl, found = x, true
		}
	}
	if !found {
		sl = ref + atr
	}
	return math.Max(sl, ref+minSLATR*atr)
}

func manualEntry() {
	if position != nil {
		logf("ℹ️ Entry button: already in %s — ignored", position.Symbol)
		return
	}
	ef, es := liveEMAs()
	if isN(ef) || isN(es) || !(atrVal > 0) {
		logf("⚠️ Entry button: indicators not ready yet")
		return
	}
	var side string
	switch {
	case ef > es:
		side = "CE"
	case ef < es:
		side = "PE"
	default:
		logf("⚠️ Entry button: %s%d = %s%d — no direction, no entry", ma, emaFast, ma, emaSlow)
		return
	}
	ce := side == "CE"
	gap, thr := math.Abs(ef-es), gapThreshold()
	logf("🖐 Entry button | live %s%d=%.2f %s%d=%.2f → %s | gap %.2f (min %.2f)",
		ma, emaFast, ef, ma, emaSlow, es, side, gap, thr)
	if gap < thr {
		logf("⛔ Entry button: gap %.2f < %.2f — no entry", gap, thr)
		return
	}
	if manualEntryNeedsVWAP {
		ok, known := vwapOK(side)
		if !known {
			logf("⚠️ Entry button: VWAP not available yet — no entry")
			return
		}
		if !ok {
			logf("⛔ Entry button: %s but futures %.2f %s VWAP %.2f — no entry",
				side, futLTP, pick(ce, "≤", "≥"), futVWAP)
			return
		}
	}
	if niftySpot == 0 {
		logf("⚠️ Entry button: no spot price")
		return
	}
	sl := pickSL(side, nil, niftySpot, crossSLATR*atrVal)
	enter(side, fmt.Sprintf("ENTRY BUTTON: live %s%d%s%s%d + gap %.2f",
		ma, emaFast, pick(ce, ">", "<"), ma, emaSlow, gap), sl, "MANUAL")
}

func consecHit() bool {
	return stratOn("F_CONSEC") && maxConsecLosses != 0 && float64(day.consec) >= maxConsecLosses
}

func checkDailyLimits() {
	if day.halted {
		return
	}
	switch {
	case day.pnl >= maxDailyProfit:
		day.halted = true
		day.phase = fmt.Sprintf("Done — daily profit target ₹%.0f reached", maxDailyProfit)
		logf("🏆 Daily profit ₹%.0f ≥ ₹%.0f — no more trades today", day.pnl, maxDailyProfit)
	case day.pnl <= maxDailyLoss:
		day.halted = true
		day.phase = fmt.Sprintf("Done — daily loss limit ₹%.0f reached", maxDailyLoss)
		logf("🛑 Daily loss ₹%.0f ≤ ₹%.0f — no more trades today", day.pnl, maxDailyLoss)
	case consecHit():
		day.halted = true
		day.phase = fmt.Sprintf("Done — %d losses in a row", day.consec)
		logf("🛑 %d losses in a row — no more trades today", day.consec)
	case maxLossesDay != 0 && day.losses >= maxLossesDay:
		day.halted = true
		day.phase = fmt.Sprintf("Done — %d losing trades today", day.losses)
		logf("🛑 %d losing trades today — no more trades today", day.losses)
	}
}

// freshLTP: LTP from the WebSocket if fresh, else from REST (at most once per ltpMaxAgeSec).
func freshLTP(token, symbol string) float64 {
	if px := optLTP[token]; px != 0 && nowSec()-lastTick[token] <= ltpMaxAgeSec {
		return px
	}
	if symbol != "" {
		q, err := broker.LTP(symbol, token)
		lastTick[token] = nowSec() // throttles REST calls even on failure
		if err != nil {
			logf("⚠️ ltpData failed → %v", err)
		} else if q != 0 {
			optLTP[token] = q
			return q
		}
	}
	return 0
}

func spotStale() bool { return nowSec()-lastTick[spotToken] > spotStaleSec }

func wsOption(token string, sub bool) {
	action := 0
	if sub {
		action = 1
	}
	if err := wsSubscribe("opt", action, 1, 2, token); err != nil {
		logf("⚠️ option (un)subscribe → %v", err)
	}
}

func setIdlePhase() {
	if day.halted {
		return
	}
	names := map[string]string{"ORB": "ORB", "SR_PDHL": "PDH/PDL", "SR_INTRADAY": "swing S/R", "TREND": "EMA pullback"}
	var on []string
	for _, s := range switchDefs {
		if s.group == "strategy" && switchOn[s.key] {
			on = append(on, names[s.key])
		}
	}
	switch {
	case len(on) == 0:
		day.phase = "All strategies switched OFF"
	case !day.orReady:
		day.phase = fmt.Sprintf("Building opening range (%s–%s)", fmtHM(orStart), fmtHM(orEnd))
	default:
		day.phase = "Watching: " + strings.Join(on, ", ")
	}
}

func enter(side, reason string, slSpot float64, setup string) {
	nowT := tod(clock())
	if position != nil {
		return
	}
	if !botRunning {
		logf("⏸ %s signal (%s) — bot stopped, skipped", side, reason)
		return
	}
	if day.halted {
		logf("⛔ %s signal skipped — %s", side, day.phase)
		return
	}
	if day.trades >= maxTradesDay {
		logf("⛔ Max trades reached — entry skipped")
		return
	}
	if maxLossesDay != 0 && day.losses >= maxLossesDay {
		logf("⛔ Max losing trades reached — entry skipped")
		return
	}
	if consecHit() {
		logf("⛔ %d losses in a row — entry skipped", day.consec)
		return
	}
	if day.pnl >= maxDailyProfit {
		logf("🏆 Daily profit target reached — entry skipped")
		return
	}
	if day.pnl <= maxDailyLoss {
		logf("🛑 Daily loss limit reached — entry skipped")
		return
	}
	if !(firstEntry <= nowT && nowT < entryCutoff) {
		logf("⏰ %s signal outside entry window (%s–%s) — skipped", side, fmtHM(firstEntry), fmtHM(entryCutoff))
		return
	}
	if niftySpot == 0 {
		logf("⚠️ No spot price — entry skipped")
		return
	}
	if spotStale() {
		logf("⚠️ Spot feed stale (> %gs) — entry skipped", spotStaleSec)
		return
	}

	spot := niftySpot
	slPts := slSpot - spot
	if side == "CE" {
		slPts = spot - slSpot
	}
	if slPts <= 0 {
		logf("⛔ %s %s skipped — spot %.2f already beyond SL %.2f", setup, side, spot, slSpot)
		return
	}
	if mx := maxSLPts(); slPts > mx {
		logf("⛔ %s %s skipped — SL %.1f pts > max %.1f (spot %.2f, SL %.2f, ATR %.1f)",
			setup, side, slPts, mx, spot, slSpot, or0(atrVal))
		return
	}

	atm := int(roundHalfEven(spot/strikeStep)) * strikeStep
	strike := atm - otmLevels*strikeStep
	if side == "CE" {
		strike = atm + otmLevels*strikeStep
	}
	in, ok := optionMap[optKey{activeExpiry, strike, side}]
	if !ok {
		logf("❌ No instrument for %d%s exp %s", strike, side, activeExpiry)
		return
	}
	price := freshLTP(in.token, in.symbol)
	if price == 0 {
		logf("❌ LTP unavailable for %s — entry aborted", in.symbol)
		return
	}

	var lots int
	if fixedLots != 0 {
		lots = fixedLots
	} else {
		lots = max(1, int(capital*capitalUse/(price*lotSize)))
		if riskPerTrade != 0 {
			riskLot := slPts * optionDelta * lotSize
			lotsRisk := lots
			if riskLot > 0 {
				lotsRisk = int(riskPerTrade / riskLot)
			}
			if lotsRisk < 1 {
				logf("⚠️ 1 lot risks ≈ ₹%.0f > RISK_PER_TRADE ₹%g — trading 1 lot", riskLot, riskPerTrade)
			}
			lots = max(1, min(lots, lotsRisk))
		}
		if maxLots != 0 && lots > maxLots {
			logf("ℹ️ Capital allows %d lots at ₹%.2f — capped at MAX_LOTS %d", lots, price, maxLots)
			lots = maxLots
		}
	}
	qty := lots * lotSize

	if paperMode {
		logf("📋 PAPER BUY %s @ %.2f qty=%d", in.symbol, price, qty)
	} else {
		placed, ids := placeOrderChunked(in.symbol, in.token, "BUY", qty)
		if placed == 0 {
			logf("❌ BUY failed — trade aborted")
			return
		}
		fqty, fpx, ok := getFill(ids)
		switch {
		case !ok:
			qty = placed
			logf("⚠️ BUY fill not confirmed — using accepted qty %d @ LTP %.2f. CHECK BROKER", qty, price)
		case fqty == 0:
			logf("❌ BUY not filled (rejected/cancelled) — trade aborted")
			return
		default:
			qty, price = fqty, fpx
			logf("✅ BUY filled %d @ %.2f", qty, price)
		}
	}

	plannedLoss := slPts * optionDelta * float64(qty)
	backstop := -roundHalfEven(backstopMult * plannedLoss)
	if maxTradeLoss != 0 && maxTradeLoss > backstop { // hard per-trade ₹ cap is tighter → use it
		backstop = maxTradeLoss
	}
	if maxTradeLoss != 0 && plannedLoss > -maxTradeLoss {
		logf("⚠️ Planned SL loss ≈ ₹%.0f > max trade loss ₹%.0f — the ₹%.0f exit will fire before the spot SL on this trade",
			plannedLoss, -maxTradeLoss, -maxTradeLoss)
	}

	position = &Position{PlannedLoss: roundHalfEven(plannedLoss), Backstop: backstop,
		Side: side, Symbol: in.symbol, Token: in.token, Entry: price, Qty: qty,
		Reason: reason, Setup: setup, Time: clock().Format("15:04:05"), T0: nowSec(),
		EntrySpot: spot, SLSpot: round2(slSpot), SLPts: round2(slPts), Peak: price,
		TgtLogged: nan, TrailGap: nan, TrailStop: nan, Level: nan}
	wsOption(in.token, true)
	day.trades++
	day.phase = fmt.Sprintf("In %s (%s) — SL spot %.2f", side, setup, slSpot)
	logf("🟢 BUY %s [%s] → %s @ %.2f | qty=%d (%d lots) | %s | trade %d/%d",
		side, setup, in.symbol, price, qty, qty/lotSize, reason, day.trades, maxTradesDay)
	logf("✂️ SL spot %.2f (%.1f pts) ≈ −₹%.0f | emergency backstop ₹%.0f | trail +%g→−%g, +%g→−%g, +%g→−%g",
		slSpot, slPts, plannedLoss, backstop, beTrigger, beTrail, trail2Trigger, trail2Gap, targetPoints, targetTrail)
}

func recordTrade(p *Position, price float64, qty int, reason string) float64 {
	pnl := round2((price - p.Entry) * float64(qty))
	day.pnl += pnl
	if pnl < 0 {
		day.losses++
		day.consec++
	} else {
		day.consec = 0
	}
	tradeHistory = append(tradeHistory, Trade{Symbol: p.Symbol, Side: p.Side, Entry: round2(p.Entry),
		Exit: round2(price), Qty: qty, PNL: pnl, Type: p.Setup + " / " + reason, In: p.Time,
		Out: clock().Format("15:04:05")})
	return pnl
}

func exitPosition(reason string) {
	p := position
	if p == nil {
		return
	}
	if p.ExitFailed && reason != "MANUAL" {
		return // don't spam sells — use Exit Now / broker
	}
	price := freshLTP(p.Token, p.Symbol)
	if price == 0 {
		price = p.Entry
	}

	if paperMode {
		logf("📋 PAPER SELL %s @ %.2f qty=%d", p.Symbol, price, p.Qty)
	} else {
		remaining := p.Qty
		sold, val := 0, 0.0
		for attempt := 0; attempt < 3; attempt++ {
			placed, ids := placeOrderChunked(p.Symbol, p.Token, "SELL", remaining)
			if len(ids) > 0 {
				fqty, fpx, ok := getFill(ids)
				if !ok { // unknown → assume accepted qty went through
					fqty, fpx = placed, 0
					logf("⚠️ SELL fill not confirmed — assuming accepted qty. CHECK BROKER")
				}
				if fqty > 0 {
					if fpx == 0 {
						fpx = price
					}
					sold += fqty
					val += float64(fqty) * fpx
					remaining -= fqty
				}
			}
			if remaining <= 0 {
				break
			}
			sleep(time.Second)
		}
		if sold > 0 {
			price = val / float64(sold)
		}
		if remaining > 0 {
			if sold > 0 {
				part := recordTrade(p, price, sold, reason+" (partial)")
				logf("🟠 Partial exit %d @ %.2f | PNL ₹%.0f", sold, price, part)
			}
			p.Qty, p.ExitFailed = remaining, true
			day.halted = true
			day.phase = fmt.Sprintf("⚠️ EXIT FAILED — %d qty %s still open", remaining, p.Symbol)
			logf("❌ SELL incomplete — %d qty of %s STILL OPEN. Bot halted. Press Exit Now or exit at the broker.",
				remaining, p.Symbol)
			return
		}
	}

	pnl := recordTrade(p, price, p.Qty, reason)
	logf("🔴 EXIT %s (%s) → %s @ %.2f | PNL ₹%.0f | Day ₹%.0f | losses %d/%d | in a row %d",
		p.Side, reason, p.Symbol, price, pnl, day.pnl, day.losses, maxLossesDay, day.consec)
	wsOption(p.Token, false)
	position = nil
	setIdlePhase()
	checkDailyLimits()
}

// basisMove: profit in points on the chosen basis; NaN = unknown.
func basisMove(p *Position, optPx float64) float64 {
	if pointsBasis == "SPOT" {
		if niftySpot == 0 || spotStale() {
			return nan
		}
		if p.Side == "CE" {
			return niftySpot - p.EntrySpot
		}
		return p.EntrySpot - niftySpot
	}
	if optPx == 0 {
		return nan
	}
	return optPx - p.Entry
}

func managePosition() {
	p := position
	if p == nil || p.ExitFailed {
		return
	}
	ce := p.Side == "CE"

	if niftySpot != 0 && !spotStale() {
		if (ce && niftySpot <= p.SLSpot) || (!ce && niftySpot >= p.SLSpot) {
			logf("✂️ SL hit: spot %.2f %s %.2f", niftySpot, pick(ce, "≤", "≥"), p.SLSpot)
			exitPosition("SL")
			return
		}
	}

	px := freshLTP(p.Token, p.Symbol)
	if px != 0 && px > p.Peak {
		p.Peak = px
	}
	mv := basisMove(p, px)
	if isN(mv) {
		return
	}
	if mv > p.PeakMove {
		p.PeakMove = mv
	}

	if !p.Stage2 && p.PeakMove >= stage2Trigger {
		p.Stage2 = true
		logf("🪜 +%.1f → a candle close beyond %s%d will exit", p.PeakMove, ma, emaFast)
	}

	gap, tier := nan, ""
	switch {
	case p.PeakMove >= targetPoints:
		gap, tier = targetTrail, "TARGET TRAIL"
	case p.PeakMove >= trail2Trigger:
		gap, tier = trail2Gap, "TRAIL +25"
	case p.PeakMove >= beTrigger:
		gap, tier = beTrail, "TRAIL +15"
	}

	if !isN(gap) && gap != p.TrailGap {
		p.TrailGap = gap
		p.BEOn = true
		if tier == "TARGET TRAIL" {
			p.TgtOn = true
			logf("🎯 Target +%g hit (move +%.1f) → trailing %g pts below the high", targetPoints, p.PeakMove, gap)
		} else {
			logf("🔒 +%.1f → trailing %g pts below the high", p.PeakMove, gap)
		}
		day.phase = fmt.Sprintf("In %s — trail active (high − %g)", p.Side, gap)
	}

	if !isN(gap) {
		stop := p.PeakMove - gap
		if isN(p.TrailStop) || stop > p.TrailStop {
			lastLogged := p.TgtLogged
			if isN(lastLogged) {
				lastLogged = -1e9
			}
			if isN(p.TrailStop) || stop-lastLogged >= 1 {
				logf("🔒 Trail ↑ locks +%.1f pts", stop)
				p.TgtLogged = stop
			}
			p.TrailStop = stop
		}
		stop = p.TrailStop
		if mv <= stop {
			logf("🔒 Trail hit: move %+.1f ≤ +%.1f (high +%.1f, gap %g)", mv, stop, p.PeakMove, gap)
			exitPosition(tier)
			return
		}
	}

	if timeStopMin != 0 && !p.TgtOn && nowSec()-p.T0 >= timeStopMin*60 {
		logf("⏱ Time stop: target not reached in %d min (move %+.1f)", timeStopMin, mv)
		exitPosition("TIME STOP")
	}
}

// barsOn: bars of date d with start <= time < end (-1 = no bound).
func barsOn(bars []Bar, d string, start, end int) []Bar {
	var out []Bar
	for _, b := range bars {
		t := bucketTime(b.Bucket)
		if t.Format("2006-01-02") != d {
			continue
		}
		if start >= 0 && tod(t) < start {
			continue
		}
		if end >= 0 && tod(t) >= end {
			continue
		}
		out = append(out, b)
	}
	return out
}

// todayStart: index of the first candle of today (len(bars) if none).
func todayStart(bars []Bar) int {
	today := todayStr()
	for i, b := range bars {
		if bucketDate(b.Bucket) == today {
			return i
		}
	}
	return len(bars)
}

func btime(b Bar) string { return bucketTime(b.Bucket + span).Format("15:04") }

func hiLo(bars []Bar) (float64, float64) {
	h, l := math.Inf(-1), math.Inf(1)
	for _, b := range bars {
		h, l = math.Max(h, b.High), math.Min(l, b.Low)
	}
	return h, l
}

func barVol(b Bar) float64 {
	if v, ok := futVolHist[b.Bucket]; ok {
		return v
	}
	if v, ok := futVolLive[b.Bucket]; ok && b.Bucket != futVolFirstBkt { // first live bucket is partial
		return v
	}
	return 0
}

// volRatios: volume / median volume of the previous volLookback candles (NaN if unknown).
func volRatios(bars []Bar) []float64 {
	vols := make([]float64, len(bars))
	for i, b := range bars {
		vols[i] = barVol(b)
	}
	out := nans(len(bars))
	for i, v := range vols {
		if v == 0 {
			continue
		}
		var prev []float64
		for _, x := range vols[max(0, i-volLookback):i] {
			if x != 0 {
				prev = append(prev, x)
			}
		}
		if len(prev) < 3 {
			continue
		}
		sort.Float64s(prev)
		if m := prev[len(prev)/2]; m != 0 {
			out[i] = v / m
		}
	}
	return out
}

func volPass(r float64) bool {
	if !stratOn("F_VOLUME") {
		return true
	}
	return !isN(r) && r >= volMult
}

func volTxt(r float64) string {
	if isN(r) {
		return "vol ?"
	}
	return fmt.Sprintf("vol %.1f×", r)
}

// filterBlock: reason text when a filter blocks this entry, else "".
func filterBlock(setup, side string) string {
	if stratOn("F_VWAP") {
		ok, known := vwapOK(side)
		if !known {
			return "VWAP not available"
		}
		if !ok {
			return fmt.Sprintf("VWAP filter — %s with futures %s VWAP", side, pick(side == "CE", "below", "above"))
		}
	}
	if stratOn("F_ADX") && (setup == "TREND" || adxForBreakouts) {
		if isN(adxVal) || adxVal < adxMin {
			return fmt.Sprintf("ADX filter — ADX %.0f < %g", or0(adxVal), adxMin)
		}
	}
	return ""
}

func updateDayLevels(bars []Bar) {
	today := todayStr()
	if isN(day.pdh) && len(bars) > 0 && bucketDate(bars[len(bars)-1].Bucket) == today {
		prev := ""
		for _, b := range bars {
			if d := bucketDate(b.Bucket); d < today && d > prev {
				prev = d
			}
		}
		if prev != "" {
			day.pdh, day.pdl = hiLo(barsOn(bars, prev, -1, -1))
			pt, _ := time.Parse("2006-01-02", prev)
			logf("📌 Previous day (%s) high %.2f / low %.2f", pt.Format("02 Jan"), day.pdh, day.pdl)
		}
	}
	if day.orReady || len(bars) == 0 {
		return
	}
	lastEnd := bucketTime(bars[len(bars)-1].Bucket + span)
	if lastEnd.Format("2006-01-02") != today || tod(lastEnd) < orEnd {
		return
	}
	day.orReady = true
	ob := barsOn(bars, today, orStart, orEnd)
	if len(ob) == 0 {
		logf("⚠️ No opening-range candles for today — ORB off today")
		return
	}
	day.orHigh, day.orLow = hiLo(ob)
	logf("📏 Opening range %.2f–%.2f (%.1f pts)", day.orLow, day.orHigh, day.orHigh-day.orLow)
	if position == nil {
		setIdlePhase()
	}
}

type pivot struct {
	i     int
	price float64
}

func swingPoints(tb []Bar, k int) (highs, lows []pivot) {
	for i := k; i < len(tb)-k; i++ {
		h, l := tb[i].High, tb[i].Low
		isH, isL := true, true
		for _, b := range tb[i-k : i] {
			isH = isH && h > b.High
			isL = isL && l < b.Low
		}
		for _, b := range tb[i+1 : i+k+1] {
			isH = isH && h >= b.High
			isL = isL && l <= b.Low
		}
		if isH {
			highs = append(highs, pivot{i, h})
		}
		if isL {
			lows = append(lows, pivot{i, l})
		}
	}
	return
}

type level struct {
	key, name string
	price     float64
	sides     []string
	start     int
	lastT     int
	setup     string
}

func buildLevels(bars []Bar, t0 int, atr float64) []level {
	var lv []level
	if t0 >= len(bars) || t0 < 1 {
		return lv
	}
	if stratOn("ORB") && !isN(day.orHigh) {
		for i := t0; i < len(bars); i++ {
			if tod(bucketTime(bars[i].Bucket)) >= orEnd {
				lv = append(lv,
					level{"ORB_H", "OR high", day.orHigh, []string{"CE"}, i, orbLastEntry, "ORB"},
					level{"ORB_L", "OR low", day.orLow, []string{"PE"}, i, orbLastEntry, "ORB"})
				break
			}
		}
	}
	if stratOn("SR_PDHL") && !isN(day.pdh) {
		both := []string{"CE", "PE"}
		lv = append(lv,
			level{"PDH", "Prev-day high", day.pdh, both, t0, entryCutoff, "SR"},
			level{"PDL", "Prev-day low", day.pdl, both, t0, entryCutoff, "SR"})
	}
	if stratOn("SR_INTRADAY") && atr > 0 {
		tb := bars[t0:]
		highs, lows := swingPoints(tb, srPivotK)
		var known []float64
		for _, x := range lv {
			known = append(known, x.price)
		}
		if !isN(day.orHigh) {
			known = append(known, day.orHigh, day.orLow)
		}
		if !isN(day.pdh) {
			known = append(known, day.pdh, day.pdl)
		}
		groups := []struct {
			pts        []pivot
			side, name string
		}{{highs, "CE", "Swing high"}, {lows, "PE", "Swing low"}}
		for _, g := range groups {
			for j := len(g.pts) - 1; j >= 0; j-- { // newest first
				p := g.pts[j]
				cnt := 0
				for _, x := range lv {
					if strings.HasPrefix(x.name, g.name) {
						cnt++
					}
				}
				if cnt >= srMaxLevels {
					break
				}
				near := false
				for _, k := range known {
					if math.Abs(p.price-k) <= srMergeATR*atr {
						near = true
						break
					}
				}
				if near {
					continue
				}
				start := t0 + p.i + srPivotK + 1 // the pivot is only known K candles later
				if start >= len(bars) {
					continue
				}
				known = append(known, p.price)
				lv = append(lv, level{fmt.Sprintf("%s%d", pick(g.side == "CE", "SH", "SL"), tb[p.i].Bucket),
					g.name + " " + btime(tb[p.i]), p.price, []string{g.side}, start, entryCutoff, "SR"})
			}
		}
	}
	return lv
}

type scanState struct {
	stage, side string
	bi, ri, fi  int     // -1 = none
	rext, vr    float64 // NaN = none
	note        string
}

func waitState(note string) scanState {
	return scanState{stage: "WAIT", bi: -1, ri: -1, fi: -1, rext: nan, vr: nan, note: note}
}

// levelScan replays bars[start:] for level L:
//
//	WAIT   → a candle closes through L, ≥ brkMinCloseATR beyond, on strong volume → BROKE
//	BROKE  → a later candle comes back within retestTolATR of L, still closing on the
//	         breakout side → RETEST (none in retestMaxBars → GONE, no chase)
//	RETEST → bullish (CE) / bearish (PE) candle beyond previous high/low → FIRED
//	Any close back through L before FIRED = false breakout → WAIT.
//	GONE waits until price closes back through L, then a new cycle can start.
func levelScan(bars []Bar, start int, L float64, sides []string, atrs, vrs []float64) scanState {
	st := waitState("")
	hasCE, hasPE := slices.Contains(sides, "CE"), slices.Contains(sides, "PE")
	for i := max(start, 1); i < len(bars); i++ {
		b, pb, a := bars[i], bars[i-1], atrs[i]
		if isN(a) {
			continue
		}
		c, pc := b.Close, pb.Close
		if st.stage == "FIRED" {
			break
		}
		if st.stage == "WAIT" {
			up := hasCE && pc <= L && L < c && c-L >= brkMinCloseATR*a
			dn := hasPE && pc >= L && L > c && L-c >= brkMinCloseATR*a
			if up || dn {
				side := pick(up, "CE", "PE")
				if volPass(vrs[i]) {
					st = scanState{stage: "BROKE", side: side, bi: i, ri: -1, fi: -1, rext: nan, vr: vrs[i]}
				} else {
					st = waitState(fmt.Sprintf("weak-volume %s break at %s (%s) ignored", side, btime(b), volTxt(vrs[i])))
				}
			}
			continue
		}
		ce := st.side == "CE"
		back := (ce && c < L) || (!ce && c > L)
		if st.stage == "GONE" {
			if back {
				st = waitState("")
			}
			continue
		}
		if back {
			st = waitState(fmt.Sprintf("false %s breakout — %s closed back %s %.2f",
				st.side, btime(b), pick(ce, "below", "above"), L))
			continue
		}
		tol := retestTolATR * a
		if st.stage == "BROKE" {
			touch := (ce && b.Low <= L+tol) || (!ce && b.High >= L-tol)
			if touch {
				st.stage, st.ri = "RETEST", i
				st.rext = b.High
				if ce {
					st.rext = b.Low
				}
				if confirmOnRetestCandle && ((ce && c > b.Open) || (!ce && c < b.Open)) {
					st.stage, st.fi = "FIRED", i
				}
			} else if i-st.bi >= retestMaxBars {
				st.stage = "GONE"
			}
			continue
		}
		// RETEST
		if ce {
			st.rext = math.Min(st.rext, b.Low)
		} else {
			st.rext = math.Max(st.rext, b.High)
		}
		conf := (ce && c > b.Open && c > pb.High) || (!ce && c < b.Open && c < pb.Low)
		if conf {
			st.stage, st.fi = "FIRED", i
		} else if i-st.ri >= confirmMaxBars {
			st.stage = "GONE"
		}
	}
	return st
}

func stageText(st scanState) string {
	switch st.stage {
	case "WAIT":
		return "waiting for a break"
	case "BROKE":
		return st.side + " broke — waiting for retest"
	case "RETEST":
		return fmt.Sprintf("%s retest (%s %.2f) — waiting for confirm", st.side, pick(st.side == "CE", "low", "high"), or0(st.rext))
	case "GONE":
		return st.side + " ran away without retest — no chase"
	case "FIRED":
		return st.side + " confirmed"
	}
	return st.stage
}

type entrySignal struct {
	side, reason string
	sl           float64
	setup, key   string
	level        float64 // breakout level (level setups)
	bucket       int64   // pullback candle (TREND)
}

// levelSignals scans every level, logs stage changes and returns a signal confirmed on this candle.
func levelSignals(bars []Bar, t0 int, atrs, vrs []float64, allowEntry bool) *entrySignal {
	last := len(bars) - 1
	a := atrs[last]
	views := []levelView{}
	var sig *entrySignal
	barEnd := tod(bucketTime(bars[last].Bucket + span))
	for _, lv := range buildLevels(bars, t0, a) {
		L := lv.price
		st := waitState("")
		if lv.start <= last {
			st = levelScan(bars, lv.start, L, lv.sides, atrs, vrs)
		}
		txt := stageText(st)
		if day.fired[lv.key] {
			txt = "traded today"
		}
		views = append(views, levelView{lv.name, round2(L), txt})
		old, had := day.lvlStage[lv.key]
		now := stageKey{st.stage, st.side, st.bi, st.ri, st.note}
		if !had || old != now {
			day.lvlStage[lv.key] = now
			if st.note != "" && had {
				logf("🚫 %s %.2f: %s", lv.name, L, st.note)
			}
			switch {
			case st.stage == "BROKE":
				logf("🚪 %s %.2f: %s break (%s) — waiting for retest", lv.name, L, st.side, volTxt(st.vr))
			case st.stage == "RETEST":
				logf("↩️ %s %.2f: retest — waiting for %s confirmation", lv.name, L, pick(st.side == "CE", "bullish", "bearish"))
			case st.stage == "GONE" && had:
				logf("🏃 %s %.2f: moved away without a retest — skipped", lv.name, L)
			}
		}
		if sig != nil || !allowEntry || st.fi != last || day.fired[lv.key] {
			continue
		}
		side, c := st.side, bars[last].Close
		ce := side == "CE"
		if barEnd > lv.lastT {
			logf("⏰ %s %s confirmed after %s — skipped", lv.name, side, fmtHM(lv.lastT))
			continue
		}
		moved := L - c
		if ce {
			moved = c - L
		}
		if maxChaseATR != 0 && moved > maxChaseATR*a {
			logf("🏃 %s %s confirmed but close %.1f pts past %.2f (> %v×ATR) — not chasing", lv.name, side, moved, L, maxChaseATR)
			continue
		}
		if why := filterBlock(lv.setup, side); why != "" {
			logf("⛔ %s %s confirmed but %s — skipped", lv.name, side, why)
			continue
		}
		buf := levelSLBufATR * a
		lvl := st.rext + buf
		if ce {
			lvl = st.rext - buf
		}
		sl := pickSL(side, []float64{lvl}, c, a)
		reason := fmt.Sprintf("%s %.2f: break (%s) → retest %s %.2f → confirm close %.2f%s",
			lv.name, L, volTxt(st.vr), pick(ce, "low", "high"), st.rext, c, vwapTxt(side))
		sig = &entrySignal{side: side, reason: reason, sl: sl, setup: lv.setup, key: lv.key, level: L}
	}
	day.levelsView = views
	return sig
}

func trendSignal(bars []Bar, f, s, atrs, vrs []float64) *entrySignal {
	i := len(bars) - 1
	if i < trendLookback+2 {
		return nil
	}
	b, pb, a := bars[i], bars[i-1], atrs[i]
	if isN(f[i]) || isN(s[i]) || isN(s[i-1]) || isN(a) {
		return nil
	}
	for j := i - trendLookback; j <= i; j++ {
		if isN(f[j]) || isN(s[j]) {
			return nil
		}
	}
	for _, side := range []string{"CE", "PE"} {
		ce := side == "CE"
		if ce && !(f[i] > s[i] && (!trendNeedSlowSlope || s[i] > s[i-1])) {
			continue
		}
		if !ce && !(f[i] < s[i] && (!trendNeedSlowSlope || s[i] < s[i-1])) {
			continue
		}
		var conf bool
		if ce {
			conf = b.Close > b.Open && b.Close > f[i] && b.Close > pb.High
		} else {
			conf = b.Close < b.Open && b.Close < f[i] && b.Close < pb.Low
		}
		if !conf {
			continue
		}
		tol := trendTouchATR * a
		lastTouch := -1
		through := false
		ext := math.Inf(1)
		if !ce {
			ext = math.Inf(-1)
		}
		for j := i - trendLookback; j <= i; j++ {
			if (ce && bars[j].Low <= f[j]+tol) || (!ce && bars[j].High >= f[j]-tol) {
				lastTouch = j
			}
			if (ce && bars[j].Close < s[j]) || (!ce && bars[j].Close > s[j]) {
				through = true
			}
			if ce {
				ext = math.Min(ext, bars[j].Low)
			} else {
				ext = math.Max(ext, bars[j].High)
			}
		}
		if lastTouch < 0 {
			continue
		}
		if bars[lastTouch].Bucket <= day.trendLast {
			continue // same pullback already traded
		}
		if through {
			continue // pullback closed through EMA21 → not a pullback
		}
		if volForTrend && !volPass(vrs[i]) {
			logf("⛔ TREND %s confirmation but %s < %g× — skipped", side, volTxt(vrs[i]), volMult)
			continue
		}
		if why := filterBlock("TREND", side); why != "" {
			logf("⛔ TREND %s pullback confirmed but %s — skipped", side, why)
			continue
		}
		buf := trendSLBufATR * a
		lvl := ext + buf
		if ce {
			lvl = ext - buf
		}
		sl := pickSL(side, []float64{lvl}, b.Close, a)
		reason := fmt.Sprintf("TREND: %s%d %s %s%d, pullback to %s%d at %s, %s close %.2f | ADX %.0f%s",
			ma, emaFast, pick(ce, ">", "<"), ma, emaSlow, ma, emaFast, btime(bars[lastTouch]),
			pick(ce, "bullish", "bearish"), b.Close, or0(adxVal), vwapTxt(side))
		return &entrySignal{side: side, reason: reason, sl: sl, setup: "TREND", level: nan, bucket: bars[lastTouch].Bucket}
	}
	return nil
}

func onCandleClose(closed int64) {
	bars := closedBars()
	if len(bars) == 0 || bars[len(bars)-1].Bucket != closed {
		logf("⚠️ Candle %s missing — refetching history", bucketTime(closed).Format("15:04"))
		seedHistory(true)
		bars = closedBars()
		if len(bars) == 0 || bars[len(bars)-1].Bucket != closed {
			logf("⚠️ Still missing — skipping this candle")
			return
		}
	}
	if futToken != "" && barVol(bars[len(bars)-1]) == 0 {
		seedFutVolume(true)
	}

	closes := closesOf(bars)
	f, s := maList(closes, emaFast), maList(closes, emaSlow)
	n := len(bars)
	if n < 3 || isN(f[n-1]) || isN(s[n-1]) || isN(f[n-2]) || isN(s[n-2]) {
		logf("⚠️ Not enough candles for %ss", ma)
		return
	}
	atrs := atrList(bars)
	atrVal = atrs[n-1]
	adxVal = adxList(bars)[n-1]
	vrs := volRatios(bars)
	volRatioVal = vrs[n-1]
	emaFastVal, emaSlowVal = f[n-1], s[n-1]
	if f[n-1] > s[n-1] {
		relation = "CE"
	} else if f[n-1] < s[n-1] {
		relation = "PE"
	}

	if atrVal > 0 && minSLATR*atrVal > maxSLPts() && !day.atrWarned {
		day.atrWarned = true
		logf("⚠️ ATR %.1f → min SL %.1f > max %.1f — no trades possible until volatility drops",
			atrVal, minSLATR*atrVal, maxSLPts())
	}

	i := n - 1
	bar := bars[i]
	cl := bar.Close
	barEnd := bucketTime(bar.Bucket + span)
	cross := crossAt(f, s, i)
	if cross != "" {
		lastCross = cross + " @ " + barEnd.Format("15:04")
	}

	updateDayLevels(bars)

	if p := position; p != nil && !p.ExitFailed {
		ps := p.Side
		ce := ps == "CE"
		L := p.Level
		switch {
		case emaExitSetups[p.Setup] && cross != "" && cross != ps:
			exitPosition(ma + " CROSS")
		case emaExitSetups[p.Setup] && exitOnCloseBeyondSlow && ((ce && cl < s[i]) || (!ce && cl > s[i])):
			logf("↩️ Candle closed %.2f %s %s%d %.2f — trend failed", cl, pick(ce, "below", "above"), ma, emaSlow, s[i])
			exitPosition(fmt.Sprintf("CLOSE vs %s%d", ma, emaSlow))
		case levelFailExit && !isN(L) && ((ce && cl < L) || (!ce && cl > L)):
			logf("↩️ Candle closed %.2f back %s the level %.2f — breakout failed", cl, pick(ce, "below", "above"), L)
			exitPosition("BACK THROUGH LEVEL")
		case p.Stage2 && !p.TgtOn && ((ce && cl < f[i]) || (!ce && cl > f[i])):
			logf("🪜 Candle closed %.2f %s %s%d %.2f after +%g", cl, pick(ce, "below", "above"), ma, emaFast, f[i], stage2Trigger)
			exitPosition(fmt.Sprintf("%s%d TRAIL", ma, emaFast))
		}
	}

	if barEnd.Format("2006-01-02") != todayStr() {
		return
	}

	t0 := todayStart(bars)
	be := tod(barEnd)
	allow := position == nil && !day.halted && be >= firstEntry && be < entryCutoff && atrVal > 0
	sig := levelSignals(bars, t0, atrs, vrs, allow) // always runs → dashboard + logs
	if sig == nil && allow && stratOn("TREND") {
		sig = trendSignal(bars, f, s, atrs, vrs)
	}
	if sig == nil {
		if position == nil {
			setIdlePhase()
		}
		return
	}
	enter(sig.side, sig.reason, sig.sl, sig.setup)
	if p := position; p != nil && p.Setup == sig.setup && p.Reason == sig.reason {
		if sig.key != "" {
			day.fired[sig.key] = true
			p.Level = sig.level
		} else if sig.setup == "TREND" {
			day.trendLast = sig.bucket
		}
	}
}

func strategyLoop() {
	for {
		func() {
			mu.Lock()
			defer mu.Unlock()
			defer func() {
				if r := recover(); r != nil {
					logf("⚠️ strategy_loop: %v", r)
				}
			}()
			loopOnce()
		}()
		time.Sleep(500 * time.Millisecond)
	}
}

func loopOnce() {
	now := clock()
	wd := weekday(now)
	t := tod(now)

	if now.Format("2006-01-02") != day.date || resetReq {
		if position != nil {
			logf("⚠️ Day changed with an open position — check broker manually")
		}
		day = newDayState()
		futVWAP = 0
		vwapCalc.hasLast, vwapCalc.lastVol, vwapCalc.pv, vwapCalc.v = false, 0, 0, 0
		resetReq = false
		if wd {
			if err := loadInstruments(); err != nil {
				logf("⚠️ strategy_loop: %v", err)
			}
		}
		logf("🔄 New day state")
	}

	if autoStart && wd && !botRunning && t >= hm(9, 14) && t < entryCutoff && !day.autoStarted {
		day.autoStarted = true
		botRunning = true
		seedHistory(false)
		logf("🚀 Auto-started")
	}

	if manualExitReq {
		manualExitReq = false
		exitPosition("MANUAL")
	}
	if manualEntryReq {
		manualEntryReq = false
		manualEntry()
	}

	// Candle close → evaluate (from the first candle of the day, so the OR builds)
	if wd && marketOpen <= t && t <= hm(15, 35) {
		closed := bucketKey(now) - span
		if day.lastEvalBucket != closed && tod(bucketTime(closed)) >= marketOpen {
			day.lastEvalBucket = closed
			onCandleClose(closed)
		}
	}

	if p := position; p != nil && !p.ExitFailed {
		if px := freshLTP(p.Token, p.Symbol); px != 0 {
			mtm := (px - p.Entry) * float64(p.Qty)
			switch {
			case profitExitTarget != 0 && day.pnl+mtm >= profitExitTarget:
				logf("🏆 Profit target ₹%.0f hit (day ₹%.0f) — exiting and stopping for the day", profitExitTarget, day.pnl+mtm)
				exitPosition("PROFIT TARGET")
				day.halted = true
				if position == nil {
					day.phase = fmt.Sprintf("Done — profit target ₹%.0f reached", profitExitTarget)
				}
			case maxLossExit != 0 && day.pnl+mtm <= maxLossExit:
				logf("🛑 Loss limit ₹%.0f hit (day ₹%.0f) — exiting and stopping for the day", maxLossExit, day.pnl+mtm)
				exitPosition("LOSS LIMIT")
				day.halted = true
				if position == nil {
					day.phase = fmt.Sprintf("Done — loss limit ₹%.0f reached", maxLossExit)
				}
			case mtm <= p.Backstop:
				capped := maxTradeLoss != 0 && p.Backstop == maxTradeLoss
				logf("🚨 %s: trade loss ₹%.0f ≤ ₹%.0f (planned SL loss ≈ ₹%.0f) — exiting (bot keeps trading)",
					pick(capped, "Max trade loss", "Emergency backstop"), mtm, p.Backstop, p.PlannedLoss)
				exitPosition(pick(capped, "MAX TRADE LOSS", "BACKSTOP"))
			}
		}
	}

	if position != nil && !position.ExitFailed {
		managePosition()
	}

	if position != nil && !position.ExitFailed && t >= eodExit {
		exitPosition("EOD")
		if position == nil {
			day.phase = "Done for the day"
		}
	}
}
