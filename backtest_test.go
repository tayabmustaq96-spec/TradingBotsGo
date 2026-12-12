package main

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestLoadCandlesCSV(t *testing.T) {
	in := "time,open,high,low,close,volume,fut_close,fut_vwap\n" +
		"2026-12-14 09:20,24010,24020,24000,24015,1500,24060,24050.5\n" +
		"2026-12-14T09:15:00+05:30,24000,24012,23995,24010,,,\n"
	got, err := loadCandlesCSV(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Close != 24010 || got[0].Volume != 0 { // sorted by time
		t.Fatalf("got %+v", got)
	}
	if got[1].Volume != 1500 || got[1].FutVWAP != 24050.5 || got[1].Bucket-got[0].Bucket != span {
		t.Fatalf("got %+v", got[1])
	}
	for _, bad := range []string{"open,high\n1,2\n", "time,open,high,low,close\n2026-12-14 09:15,1,0,5,1\n"} {
		if _, err := loadCandlesCSV(strings.NewReader(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// scenario: a quiet Friday sets the previous-day high at 24015; on Monday price breaks
// it on 3× volume, retests it, confirms, rallies 80 points and then drops.
func breakoutScenario() []histBar {
	var out []histBar
	add := func(at time.Time, o, h, l, c, v float64) {
		out = append(out, histBar{Bar{at.Unix(), o, h, l, c}, v, c + 50, 24000})
	}
	fri := time.Date(2026, 12, 11, 9, 15, 0, 0, time.Local)
	for i := 0; i < 75; i++ {
		c := 24000 + 5*math.Sin(float64(i))
		add(fri.Add(time.Duration(i)*5*time.Minute), c, c+10, c-10, c, 1000)
	}
	mon := time.Date(2026, 12, 14, 9, 15, 0, 0, time.Local)
	bar := func(i int) time.Time { return mon.Add(time.Duration(i) * 5 * time.Minute) }
	for i := 0; i < 5; i++ {
		add(bar(i), 24004, 24008, 24000, 24005, 1000)
	}
	add(bar(5), 24006, 24030, 24004, 24025, 3000) // break above the ~24015 PDH on volume
	add(bar(6), 24020, 24026, 24016, 24024, 1200) // retest + bullish close → confirm
	for i, c := range []float64{24040, 24055, 24070, 24085, 24100} {
		add(bar(7+i), c-12, c+3, c-14, c, 1200)
	}
	add(bar(12), 24100, 24102, 24060, 24065, 1500) // sharp drop → trail exit
	for i := 13; i < 20; i++ {
		add(bar(i), 24065, 24070, 24060, 24066, 1000)
	}
	return out
}

func withSwitches(t *testing.T, on map[string]bool) {
	t.Helper()
	saved := map[string]bool{}
	for k, v := range switchOn {
		saved[k] = v
	}
	for k, v := range on {
		switchOn[k] = v
	}
	t.Cleanup(func() { switchOn = saved })
}

func TestBacktestBreakoutRetest(t *testing.T) {
	withSwitches(t, map[string]bool{"TREND": false, "SR_INTRADAY": false, "ORB": false, "SR_PDHL": true})
	trades := runBacktest(breakoutScenario())
	if len(trades) != 1 {
		t.Fatalf("want 1 trade, got %d: %+v", len(trades), trades)
	}
	tr := trades[0]
	if tr.Setup != "SR" || tr.Side != "CE" || tr.Entry != 24024 || tr.ExitWhy != "TARGET TRAIL" || tr.Points < 60 {
		t.Fatalf("unexpected trade %+v", tr)
	}
	if tr.EntryTime.Format("15:04") != "09:50" {
		t.Fatalf("entered at %s, want the 09:50 confirm close", tr.EntryTime.Format("15:04"))
	}
}

func TestBacktestVolumeFilterBlocksWeakBreak(t *testing.T) {
	withSwitches(t, map[string]bool{"TREND": false, "SR_INTRADAY": false, "ORB": false, "SR_PDHL": true})
	h := breakoutScenario()
	for i := range h {
		h[i].Volume = 1000 // break candle no longer stands out
	}
	if trades := runBacktest(h); len(trades) != 0 {
		t.Fatalf("weak-volume break traded: %+v", trades)
	}
}

func TestManageSimGapThroughStop(t *testing.T) {
	p := &btPos{btTrade: btTrade{Side: "CE", Entry: 24000, SL: 23980}, level: nan, trailStop: nan,
		t0: time.Date(2026, 12, 14, 10, 0, 0, 0, time.Local)}
	px, why := manageSim(p, Bar{0, 23970, 23975, 23960, 23965}, 0, 0, "", p.t0.Add(5*time.Minute))
	if why != "SL" || px != 23970 {
		t.Fatalf("gap-down exit = %v %q, want the 23970 open", px, why)
	}
}

func TestSummarize(t *testing.T) {
	st := summarize([]btTrade{{PNL: 1000}, {PNL: -400}, {PNL: -600}, {PNL: 1500}})
	if st.Trades != 4 || st.WinRate != 50 || st.PNL != 1500 || st.ProfitFactor != 2.5 || st.MaxDrawdown != 1000 {
		t.Fatalf("%+v", st)
	}
}
