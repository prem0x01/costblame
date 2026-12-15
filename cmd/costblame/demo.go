package main

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/prem0x01/costblame/internal/correlate"
	"github.com/prem0x01/costblame/internal/narrative"
	sqlitestore "github.com/prem0x01/costblame/internal/store/sqlite"
	"github.com/prem0x01/costblame/pkg/models"
)

// demoCmd fills a separate database with a month of realistic spend and deploys
// and runs the real correlation engine over it, so the UI can be seen working
// (and screenshotted) without a cloud account. It never touches an existing
// database: the target must be new or empty.
func demoCmd() *cobra.Command {
	var dsn string
	cmd := &cobra.Command{
		Use:   "demo",
		Short: "Create a demo database with sample spend, deploys and scored suspects",
		Long: "Creates a separate SQLite database with 30 days of sample AWS spend for seven services,\n" +
			"a handful of spikes and the deploys around them, then runs the real correlation engine\n" +
			"over it. Serve it with:\n\n" +
			"  COSTBLAME_DATABASE_DSN=costblame-demo.db costblame serve",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDemo(cmd.Context(), dsn, time.Now().UTC())
		},
	}
	cmd.Flags().StringVar(&dsn, "db", "costblame-demo.db", "path of the demo database to create (must not exist or be empty)")
	return cmd
}

type demoService struct {
	name string
	base float64 // typical daily spend
}

var demoServices = []demoService{
	{"Amazon Elastic Compute Cloud - Compute", 1180},
	{"Amazon Relational Database Service", 520},
	{"AWS Lambda", 162},
	{"Amazon DynamoDB", 88},
	{"Amazon Simple Storage Service", 41},
	{"Amazon CloudFront", 33},
	{"Amazon Simple Queue Service", 12},
}

// demoSpike multiplies a service's spend on a day (days ago, 0 = today).
type demoSpike struct {
	service string
	daysAgo int
	factor  float64
}

type demoDeploy struct {
	hoursBefore float64 // before the start of the given day
	daysAgo     int
	repo        string
	pr          int
	title       string
	author      string
	team        string
	services    []string
	files       []string
	labels      []string
}

func runDemo(ctx context.Context, dsn string, now time.Time) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if fi, err := os.Stat(dsn); err == nil && fi.Size() > 0 {
		store, err := sqlitestore.New(dsn)
		if err != nil {
			return err
		}
		n, _ := store.AnomalyStateCounts(ctx)
		store.Close()
		total := 0
		for _, v := range n {
			total += v
		}
		if total > 0 {
			return fmt.Errorf("%s already holds data; pick a new path with --db", dsn)
		}
	}
	store, err := sqlitestore.New(dsn)
	if err != nil {
		return fmt.Errorf("opening %s: %w", dsn, err)
	}
	defer store.Close()
	if err := store.Migrate(ctx); err != nil {
		return err
	}

	today := now.Truncate(24 * time.Hour)
	dayStart := func(daysAgo int) time.Time { return today.AddDate(0, 0, -daysAgo) }
	rng := rand.New(rand.NewSource(42))

	// An older, already-settled spike: alice's change caused an RDS jump that
	// someone confirmed, which gives her a track record the scorer will use.
	older := []demoSpike{{"Amazon Relational Database Service", 13, 1.75}}
	recent := []demoSpike{
		{"AWS Lambda", 1, 2.55},
		{"Amazon DynamoDB", 2, 1.85},
		{"Amazon Elastic Compute Cloud - Compute", 3, 1.62},
		{"Amazon Simple Storage Service", 1, 2.9},
		{"Amazon CloudFront", 6, 1.9},
	}
	spikeAt := map[string]map[int]float64{}
	for _, s := range append(append([]demoSpike{}, older...), recent...) {
		if spikeAt[s.service] == nil {
			spikeAt[s.service] = map[int]float64{}
		}
		spikeAt[s.service][s.daysAgo] = s.factor
	}

	// 30 days of spend per service: a weekly rhythm, noise, and the spikes.
	const days = 30
	var snaps []models.CostSnapshot
	anomalies := map[int][]models.CostSnapshot{} // by daysAgo
	for _, svc := range demoServices {
		var series []float64
		for d := days; d >= 1; d-- {
			v := svc.base * (1 + 0.06*rng.NormFloat64())
			if wd := dayStart(d).Weekday(); wd == time.Saturday || wd == time.Sunday {
				v *= 0.86
			}
			if f, ok := spikeAt[svc.name][d]; ok {
				v = svc.base * f * (1 + 0.02*rng.NormFloat64())
			}
			series = append(series, math.Round(v*100)/100)
		}
		for i, v := range series {
			d := days - i
			start := dayStart(d)
			prev := v
			if i > 0 {
				prev = series[i-1]
			}
			snap := models.CostSnapshot{
				ID:            models.SnapshotID("aws", svc.name, start, start.Add(24*time.Hour), models.GranularityDaily),
				CollectedAt:   start.Add(24*time.Hour + 6*time.Hour),
				PeriodStart:   start,
				PeriodEnd:     start.Add(24 * time.Hour),
				Source:        "aws",
				Service:       svc.name,
				Region:        "us-east-1",
				Tags:          map[string]string{},
				AmountUSD:     v,
				PrevAmountUSD: prev,
				DeltaUSD:      math.Round((v-prev)*100) / 100,
				Granularity:   models.GranularityDaily,
			}
			if prev > 0 {
				snap.DeltaPct = (v - prev) / prev * 100
			}
			if _, ok := spikeAt[svc.name][d]; ok {
				snap.IsAnomaly = true
				snap.AnomalyScore = robustZ(series[max(0, i-30):i], v)
				anomalies[d] = append(anomalies[d], snap)
			}
			if snap.CollectedAt.After(now) {
				snap.CollectedAt = now.Add(-time.Duration(rng.Intn(90)+10) * time.Minute)
			}
			snaps = append(snaps, snap)
		}
	}

	deploys := []demoDeploy{
		// The settled RDS spike.
		{5, 13, "acme/orders-api", 577, "Run nightly order reconciliation against the primary", "alice", "payments", []string{"rds"},
			[]string{"jobs/reconcile/schedule.yaml", "internal/db/replica.go"}, []string{"backend"}},
		// AWS Lambda, yesterday: the culprit, and a plausible distraction.
		{6, 1, "acme/payments-api", 847, "Enable provisioned concurrency for payment-authorizer", "alice", "payments", []string{"lambda"},
			[]string{"infra/lambda/payment-authorizer.tf", "infra/lambda/variables.tf", "services/authorizer/handler.ts"}, []string{"infra", "performance"}},
		{31, 1, "acme/payments-api", 851, "Bump Node runtime to 20.x for checkout handlers", "bob", "payments", []string{"lambda"},
			[]string{"infra/lambda/runtime.tf", "package.json", "package-lock.json"}, []string{"dependencies"}},
		{3, 1, "acme/storefront", 2291, "Update holiday banner copy", "fatima", "web", nil,
			[]string{"src/components/Banner.tsx", "src/i18n/en.json"}, []string{"frontend"}},
		// DynamoDB, two days ago.
		{8, 2, "acme/orders-api", 398, "Add GSI on orders.customer_id for order history", "chen", "orders", []string{"dynamodb"},
			[]string{"infra/dynamodb/orders.tf", "internal/store/orders.go"}, []string{"infra"}},
		{40, 2, "acme/search-indexer", 402, "Switch search indexer table to on-demand capacity", "erin", "search", []string{"dynamodb"},
			[]string{"infra/dynamodb/search.tf"}, []string{"infra", "cost"}},
		// EC2, three days ago.
		{10, 3, "acme/platform-infra", 612, "Scale web fleet to m7i.2xlarge for load test", "dana", "platform", []string{"ec2"},
			[]string{"terraform/ec2/web-asg.tf", "terraform/ec2/launch-template.tf"}, []string{"infra"}},
		{20, 3, "acme/platform-infra", 615, "Rotate TLS certificates on the edge proxies", "dana", "platform", nil,
			[]string{"terraform/acm/certs.tf"}, []string{"security"}},
		// CloudFront, six days ago: dismissed later.
		{14, 6, "acme/storefront", 2270, "Serve product images in AVIF", "fatima", "web", []string{"cloudfront"},
			[]string{"next.config.js", "src/lib/images.ts"}, []string{"frontend", "performance"}},
		// Unrelated background deploys.
		{50, 4, "acme/storefront", 2280, "Fix typo on checkout page", "fatima", "web", nil, []string{"src/pages/checkout.tsx"}, nil},
		{70, 2, "acme/notifications", 133, "Retry SMS sends with jitter", "gus", "growth", []string{"sqs"}, []string{"worker/retry.go"}, nil},
	}
	saveDeploys := func(filter func(demoDeploy) bool) error {
		for _, d := range deploys {
			if !filter(d) {
				continue
			}
			at := dayStart(d.daysAgo).Add(-time.Duration(d.hoursBefore * float64(time.Hour)))
			sha := fmt.Sprintf("%016x%016x%08x", rng.Uint64()|1<<63, rng.Uint64(), rng.Uint32())
			ev := models.DeployEvent{
				ID:               uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("demo-%s-%d", d.repo, d.pr))),
				OccurredAt:       at,
				Source:           models.DeploySource("github"),
				Repository:       d.repo,
				Branch:           "main",
				CommitSHA:        sha,
				PRNumber:         d.pr,
				PRTitle:          d.title,
				PRAuthor:         d.author,
				PRTeam:           d.team,
				PRLabels:         nonNil(d.labels),
				ChangedFiles:     nonNil(d.files),
				InferredServices: nonNil(d.services),
				Environment:      "production",
				Status:           models.DeployStatusSuccess,
			}
			if err := store.UpsertDeployEvent(ctx, ev); err != nil {
				return err
			}
		}
		return nil
	}

	engine := correlate.NewEngine(store, &narrative.NoopGenerator{}, demoNotifier{}, time.Minute, 0.10).WithRescoreWindow(0)

	// Round 1: history and the older spike, scored and confirmed.
	var history []models.CostSnapshot
	for _, s := range snaps {
		if !s.IsAnomaly || s.PeriodStart.Before(dayStart(10)) {
			history = append(history, s)
		}
	}
	if err := store.SaveCostSnapshots(ctx, history); err != nil {
		return err
	}
	if err := saveDeploys(func(d demoDeploy) bool { return d.daysAgo >= 10 }); err != nil {
		return err
	}
	if err := engine.RunOnce(ctx); err != nil {
		return err
	}
	for _, a := range anomalies[13] {
		if err := reviewBest(ctx, store, a.ID, models.BlameStatusConfirmed, "priya", now.Add(-12*24*time.Hour)); err != nil {
			return err
		}
	}

	// Round 2: the recent spikes and their deploys.
	var rest []models.CostSnapshot
	for _, s := range snaps {
		if s.IsAnomaly && !s.PeriodStart.Before(dayStart(10)) {
			rest = append(rest, s)
		}
	}
	if err := store.SaveCostSnapshots(ctx, rest); err != nil {
		return err
	}
	if err := saveDeploys(func(d demoDeploy) bool { return d.daysAgo < 10 }); err != nil {
		return err
	}
	if err := engine.RunOnce(ctx); err != nil {
		return err
	}

	// A little history of human decisions.
	for _, a := range anomalies[3] {
		if err := reviewBest(ctx, store, a.ID, models.BlameStatusConfirmed, "dana", now.Add(-2*24*time.Hour)); err != nil {
			return err
		}
	}
	for _, a := range anomalies[6] {
		if err := reviewBest(ctx, store, a.ID, models.BlameStatusDismissed, "fatima", now.Add(-5*24*time.Hour)); err != nil {
			return err
		}
	}

	counts, _ := store.AnomalyStateCounts(ctx)
	edges, _ := store.BlameStatusCounts(ctx)
	fmt.Printf("Demo database written to %s\n", dsn)
	fmt.Printf("  %d days of spend for %d services, %d spikes, %d deploys\n", days, len(demoServices), len(older)+len(recent), len(deploys))
	fmt.Printf("  spikes: %v\n  suspects: %v\n\n", counts, edges)
	fmt.Printf("Serve it with:\n  COSTBLAME_DATABASE_DSN=%s costblame serve\n", dsn)
	return nil
}

// reviewBest confirms or dismisses a spike's best suspect.
func reviewBest(ctx context.Context, store *sqlitestore.Store, snap uuid.UUID, status models.BlameStatus, who string, at time.Time) error {
	edges, err := store.BlameEdgesBySnapshot(ctx, snap)
	if err != nil || len(edges) == 0 {
		return err
	}
	return store.ReviewBlameEdge(ctx, edges[0].ID, status, who, at)
}

// robustZ is the spike's distance from the median of history, in units of the
// scaled median absolute deviation: the same measure the detector uses.
func robustZ(history []float64, v float64) float64 {
	if len(history) == 0 {
		return 0
	}
	h := append([]float64(nil), history...)
	sort.Float64s(h)
	med := median(h)
	dev := make([]float64, len(h))
	for i, x := range h {
		dev[i] = math.Abs(x - med)
	}
	sort.Float64s(dev)
	sigma := math.Max(1.4826*median(dev), 1)
	return math.Round((v-med)/sigma*10) / 10
}

func median(sorted []float64) float64 {
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// demoNotifier accepts every alert, so the engine marks them delivered.
type demoNotifier struct{}

func (demoNotifier) Send(context.Context, models.BlameGraph) error { return nil }
