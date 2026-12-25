package web_test

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	sqlitestore "github.com/prem0x01/costblame/internal/store/sqlite"
	"github.com/prem0x01/costblame/pkg/models"
)

// bill saves a service's cost per day, oldest first and ending yesterday, and
// flags the days that jumped. It returns the flagged ones.
func bill(t *testing.T, s *sqlitestore.Store, service string, usd ...float64) (spikes []models.CostSnapshot) {
	t.Helper()
	var all []models.CostSnapshot
	first := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -len(usd))
	for i, v := range usd {
		d := first.AddDate(0, 0, i)
		c := models.CostSnapshot{ID: uuid.New(), CollectedAt: d, PeriodStart: d, PeriodEnd: d.AddDate(0, 0, 1), Source: "aws", Service: service, AmountUSD: v, Granularity: models.GranularityDaily}
		if i > 0 {
			c.PrevAmountUSD, c.DeltaUSD = usd[i-1], v-usd[i-1]
			c.IsAnomaly = v > 1.5*usd[i-1]
		}
		if all = append(all, c); c.IsAnomaly {
			spikes = append(spikes, c)
		}
	}
	if err := s.SaveCostSnapshots(context.Background(), all); err != nil {
		t.Fatal(err)
	}
	return spikes
}

func page(t *testing.T, u string) (int, string) {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func has(t *testing.T, what, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("%s should say %q", what, w)
		}
	}
}

// The headline used to add up every open spike, however long ago it ended.
func TestHome_OnlyCountsWhatIsStillCostingMoney(t *testing.T) {
	srv, store := newTestServer(t)
	bill(t, store, "Over", 10, 10, 10, 10, 10, 10, 510, 10, 10, 10)
	_, body := page(t, srv.URL+"/")
	has(t, "home", body, "Nothing is running up your bill", "1 spike came back down", "Back down", "$500 in total")

	running := bill(t, store, "Running", 10, 10, 10, 10, 10, 10, 10, 60, 60, 60)
	_, body = page(t, srv.URL+"/")
	has(t, "home", body, `data-roll="extra">$50<`, "from 1 spike still running", "1 more came back down", "$150 so far, 3 days")

	// Confirming the cause doesn't make it cheaper; it stays until the cost is down.
	seedEdge(t, store, running[0], "alice", models.BlameStatusConfirmed, 0.9)
	_, body = page(t, srv.URL+"/")
	has(t, "home with a known cause", body, `data-roll="extra">$50<`, "Cause confirmed")

	// A forecast needs the whole month so far on record.
	steady := make([]float64, 45)
	for i := range steady {
		steady[i] = 5
	}
	bill(t, store, "Steady", steady...)
	if _, body = page(t, srv.URL+"/"); !strings.Contains(body, time.Now().UTC().AddDate(0, 0, -1).Format("January")) {
		t.Error("home should say what the month has come to")
	}
}

func TestSpikePage_SaysHowItWentOn(t *testing.T) {
	srv, store := newTestServer(t)
	over := bill(t, store, "Over", 10, 10, 10, 10, 10, 10, 110, 110, 10, 10)[0]
	running := bill(t, store, "Running", 10, 10, 10, 10, 10, 10, 10, 60, 60, 60)[0]
	_, body := page(t, srv.URL+"/anomalies/"+over.ID.String())
	has(t, "a spike that ended", body, "back down since", "Extra cost in total", "$200", "over 2 days")
	if strings.Contains(body, "If it continues") {
		t.Error("a spike that ended has nothing left to project")
	}
	_, body = page(t, srv.URL+"/anomalies/"+running.ID.String())
	has(t, "a running spike", body, "Extra cost so far", "$150", "If it continues", "$1.5k", "come down since")
}

func TestCloseSpike(t *testing.T) {
	srv, store := newTestServer(t)
	spike := bill(t, store, "Amazon EC2", 10, 10, 10, 10, 10, 10, 10, 60, 60, 60)[0]
	at := srv.URL + "/anomalies/" + spike.ID.String()
	post := func(u string, f url.Values) (int, string) {
		t.Helper()
		resp, err := http.PostForm(u, f)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, _ := post(at+"/close", url.Values{"reason": {"because"}}); code != http.StatusBadRequest {
		t.Errorf("an unknown reason: %d", code)
	}
	if code, _ := post(srv.URL+"/anomalies/"+uuid.NewString()+"/close", url.Values{"reason": {"planned"}}); code != http.StatusNotFound {
		t.Errorf("an unknown spike: %d", code)
	}
	if code, _ := post(srv.URL+"/anomalies/"+uuid.NewString()+"/reopen", nil); code != http.StatusNotFound {
		t.Errorf("reopening an unknown spike: %d", code)
	}
	code, body := post(at+"/close", url.Values{"reason": {"planned"}, "note": {"<b>Load\ntest</b>\u202e " + strings.Repeat("x", 300)}})
	if code != http.StatusOK {
		t.Fatalf("closing: %d %s", code, body)
	}
	has(t, "a closed spike", body, "Closed: planned or expected.", "&lt;b&gt;Load test&lt;/b&gt; xxx", "Reopen")
	if strings.Contains(body, "Close this spike") || strings.Contains(body, "\u202e") || strings.Contains(body, strings.Repeat("x", 200)) {
		t.Error("a closed spike can't be closed again, and its note is short plain text")
	}
	if _, home := page(t, srv.URL+"/"); strings.Contains(home, spike.ID.String()) {
		t.Error("a closed spike is still on the home page")
	}
	if _, list := page(t, srv.URL+"/anomalies?state=closed"); !strings.Contains(list, spike.ID.String()) {
		t.Error("a closed spike should be under its tab")
	}
	for i := 0; i < 2; i++ { // the second time someone else was faster
		if code, body = post(at+"/reopen", nil); code != http.StatusOK || !strings.Contains(body, "Close this spike") {
			t.Errorf("reopening: %d", code)
		}
	}
}

func TestServices(t *testing.T) {
	srv, store := newTestServer(t)
	_, body := page(t, srv.URL+"/services")
	has(t, "an empty list", body, "No spend yet")

	name := `Odd/<i>Service & "Co"`
	spike := bill(t, store, name, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 60, 60, 60, 60)[0]
	bill(t, store, "Steady", 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5)
	seedEdge(t, store, spike, "alice", models.BlameStatusConfirmed, 0.9)
	_, body = page(t, srv.URL+"/services")
	link := "/services/" + strings.ReplaceAll(url.PathEscape(name), "&", "&amp;")
	has(t, "the list", body, `href="`+link+`"`, "steady")
	if strings.Contains(body, "<i>Service") {
		t.Error("service names must be escaped")
	}
	code, body := page(t, srv.URL+"/services/"+url.PathEscape(name))
	if code != http.StatusOK || strings.Contains(body, "<i>Service") {
		t.Fatalf("service page: %d", code)
	}
	has(t, "the service", body, "/anomalies/"+spike.ID.String(), "Still running", "$200 so far", "@alice, confirmed", "$50 a day right now")
	if code, _ := page(t, srv.URL+"/services/Nothing"); code != http.StatusNotFound {
		t.Errorf("an unknown service: %d", code)
	}
}
