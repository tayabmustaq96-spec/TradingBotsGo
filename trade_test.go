package main

import (
	"fmt"
	"io"
	"os"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		panic(err)
	}
	time.Local = loc
	sleep = func(time.Duration) {}
	logOut = io.Discard
	os.Exit(m.Run())
}

// fakeBroker fills every order immediately at fillPx, unless rejectSide matches.
type fakeBroker struct {
	ltp        float64
	fillPx     float64
	rejectSide string
	orders     map[string]map[string]any
	n          int
}

func newFakeBroker(ltp, fillPx float64) *fakeBroker {
	return &fakeBroker{ltp: ltp, fillPx: fillPx, orders: map[string]map[string]any{}}
}

func (f *fakeBroker) PlaceOrder(symbol, token, side string, qty int) string {
	if side == f.rejectSide {
		return ""
	}
	f.n++
	id := fmt.Sprintf("o%d", f.n)
	f.orders[id] = map[string]any{"orderid": id, "status": "complete",
		"filledshares": fmt.Sprint(qty), "averageprice": f.fillPx, "side": side}
	return id
}

func (f *fakeBroker) OrderBook() ([]map[string]any, error) {
	var out []map[string]any
	for _, o := range f.orders {
		out = append(out, o)
	}
	return out, nil
}

func (f *fakeBroker) LTP(string, string) (float64, error) { return f.ltp, nil }

// liveSetup puts the bot in LIVE mode on a Monday 10:00 IST with NIFTY at 24010.
func liveSetup(t *testing.T, fb *fakeBroker) {
	t.Helper()
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, time.Local)
	clock = func() time.Time { return at }
	broker = fb
	t.Cleanup(func() { clock, broker, paperMode, position = time.Now, angelBroker{}, true, nil })

	day = newDayState()
	tradeHistory = []Trade{}
	botRunning, paperMode, position = true, false, nil
	spotToken, niftySpot, atrVal = "SPOT", 24010, 20
	lastTick = map[string]float64{"SPOT": nowSec()}
	optLTP = map[string]float64{}
	activeExpiry = "2026-12-15"
	optionMap = map[optKey]inst{{activeExpiry, 24000, "CE"}: {"NIFTY15DEC2624000CE", "111"}}
}

func TestLiveEntryAndExit(t *testing.T) {
	fb := newFakeBroker(100, 101)
	liveSetup(t, fb)

	enter("CE", "test", 23990, "TREND") // 20-pt SL → risk sizing: 3000 / (20×0.5×65) = 4 lots
	if position == nil || position.Qty != 4*lotSize || position.Entry != 101 {
		t.Fatalf("entry: %+v", position)
	}

	fb.fillPx = 110
	exitPosition("TEST")
	if position != nil || len(tradeHistory) != 1 || tradeHistory[0].PNL != 9*4*lotSize {
		t.Fatalf("exit: pos=%+v history=%+v", position, tradeHistory)
	}
}

func TestFailedSellHaltsBot(t *testing.T) {
	fb := newFakeBroker(100, 101)
	liveSetup(t, fb)
	enter("CE", "test", 23990, "TREND")

	fb.rejectSide = "SELL"
	exitPosition("SL")
	if position == nil || !position.ExitFailed || !day.halted || len(tradeHistory) != 0 {
		t.Fatalf("want open position flagged + halted: pos=%+v halted=%v", position, day.halted)
	}
	exitPosition("SL") // automatic exits must not keep spamming sells
	if fb.n != 1 {
		t.Fatalf("placed %d orders, want only the BUY", fb.n)
	}
}

func TestEntrySkippedWhenSLTooWide(t *testing.T) {
	liveSetup(t, newFakeBroker(100, 101))
	enter("CE", "test", 23900, "TREND") // 110 pts > max(20, 1.5×ATR)
	if position != nil {
		t.Fatal("entered despite SL wider than max")
	}
}
