package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/D-pixel-crime/tomato-live/internal/auth"
	"github.com/D-pixel-crime/tomato-live/internal/database"
	"github.com/D-pixel-crime/tomato-live/internal/dispatch"
	"github.com/D-pixel-crime/tomato-live/internal/handlers"
	"github.com/D-pixel-crime/tomato-live/internal/middleware"
	"github.com/D-pixel-crime/tomato-live/internal/payments"
	"github.com/D-pixel-crime/tomato-live/internal/repository"
	"github.com/D-pixel-crime/tomato-live/internal/tracking"
	"github.com/D-pixel-crime/tomato-live/migrations"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

const simWebhookSecret = "simulation-webhook-secret-32-bytes-ok"
const simJWTSecret = "simulation-jwt-secret-at-least-32-bytes"

type latencyRecorder struct {
	mu   sync.Mutex
	vals []time.Duration
}

func (l *latencyRecorder) Record(d time.Duration) {
	l.mu.Lock()
	l.vals = append(l.vals, d)
	l.mu.Unlock()
}

func (l *latencyRecorder) Summary() (count int, p50, p95, max time.Duration) {
	l.mu.Lock()
	cp := make([]time.Duration, len(l.vals))
	copy(cp, l.vals)
	l.mu.Unlock()
	if len(cp) == 0 {
		return 0, 0, 0, 0
	}
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	p50Idx := int(math.Ceil(0.50*float64(len(cp)))) - 1
	p95Idx := int(math.Ceil(0.95*float64(len(cp)))) - 1
	if p50Idx < 0 {
		p50Idx = 0
	}
	if p95Idx < 0 {
		p95Idx = 0
	}
	return len(cp), cp[p50Idx], cp[p95Idx], cp[len(cp)-1]
}

type simMetrics struct {
	ordersCreated   atomic.Int64
	ordersPaid      atomic.Int64
	ordersReady     atomic.Int64
	ordersAccepted  atomic.Int64
	ordersPickedUp  atomic.Int64
	ordersDelivered atomic.Int64
	locationUpdates atomic.Int64
	offerPolls      atomic.Int64
	offerAcceptOK   atomic.Int64
	offerAcceptConf atomic.Int64
	errors          atomic.Int64
	loggedErrors    atomic.Int64

	createLat  latencyRecorder
	webhookLat latencyRecorder
	statusLat  latencyRecorder
	acceptLat  latencyRecorder
	e2eLat     latencyRecorder
}

func (m *simMetrics) recordError(op string, status int, err error, body []byte) {
	m.errors.Add(1)
	if m.loggedErrors.Add(1) <= 15 {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		log.Printf("sim error [%s]: status=%d err=%v body=%s", op, status, err, msg)
	}
}

type simConfig struct {
	numRiders         int
	numOrders         int
	duration          time.Duration
	riderCap          int
	numRestaurants    int
	numCustomers      int
	workerCount       int
	batchSize         int
	pollInterval      time.Duration
	riderPollInterval time.Duration
	orderConcurrency  int
	drainTimeout      time.Duration
	radiusKM          float64
	cleanup           bool
	testDBURL         string
}

func main() {
	var cfg simConfig
	flag.IntVar(&cfg.numRiders, "riders", 100, "number of simulated riders")
	flag.IntVar(&cfg.numOrders, "orders", 300, "number of simulated orders")
	flag.DurationVar(&cfg.duration, "duration", 120*time.Second, "target duration over which orders are submitted")
	flag.IntVar(&cfg.riderCap, "capacity", 3, "capacity per rider")
	flag.IntVar(&cfg.numRestaurants, "restaurants", 10, "number of simulated restaurants")
	flag.IntVar(&cfg.numCustomers, "customers", 50, "number of simulated customers")
	flag.IntVar(&cfg.workerCount, "workers", 2, "number of concurrent dispatch workers")
	flag.IntVar(&cfg.batchSize, "batch-size", 20, "dispatch worker batch size")
	flag.DurationVar(&cfg.pollInterval, "poll-interval", 250*time.Millisecond, "dispatch worker poll interval")
	flag.DurationVar(&cfg.riderPollInterval, "rider-poll-interval", 1500*time.Millisecond, "rider offer poll interval")
	flag.IntVar(&cfg.orderConcurrency, "order-concurrency", 10, "max concurrent order submission flows")
	flag.DurationVar(&cfg.drainTimeout, "drain-timeout", 180*time.Second, "max time to wait for READY orders to reach DELIVERED after submissions finish")
	flag.Float64Var(&cfg.radiusKM, "radius-km", 10.0, "dispatch radius in km")
	flag.BoolVar(&cfg.cleanup, "cleanup", true, "delete all created simulation rows when finished")
	flag.Parse()

	cfg.testDBURL = os.Getenv("TEST_DATABASE_URL")
	if cfg.testDBURL == "" {
		log.Fatal("TEST_DATABASE_URL is required (simulation refuses to fall back to DATABASE_URL)")
	}
	if mainDBURL := os.Getenv("DATABASE_URL"); mainDBURL != "" && mainDBURL == cfg.testDBURL {
		log.Fatal("TEST_DATABASE_URL matches DATABASE_URL; refusing to run simulation against the main database")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := run(ctx, cfg); err != nil {
		log.Printf("simulation failed: %v", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg simConfig) (retErr error) {
	pool, err := database.Connect(ctx, cfg.testDBURL)
	if err != nil {
		return fmt.Errorf("connect test db: %w", err)
	}
	defer pool.Close()

	if err := database.Migrate(ctx, pool, migrations.Files); err != nil {
		return fmt.Errorf("migrate test db: %w", err)
	}

	tm, err := auth.NewTokenManager(simJWTSecret, time.Hour)
	if err != nil {
		return fmt.Errorf("token manager: %w", err)
	}

	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(gin.Recovery())

	actorRepo := repository.NewActorRepository(pool)
	orderRepo := repository.NewOrderRepository(pool)
	dispatchRepo := repository.NewDispatchRepository(pool)
	trackingRepo := repository.NewTrackingRepository(pool)
	hub := tracking.NewHub()
	defer hub.Close()

	etaCfg := tracking.ETAConfig{AvgSpeedKMH: 25, BufferMinutes: 3}
	pub := handlers.NewHubPublisher(trackingRepo, hub, etaCfg, log.New(io.Discard, "", 0))

	evalHandler := handlers.NewEvalHandler(actorRepo, tm)
	orderHandler := handlers.NewOrderHandler(orderRepo)
	orderHandler.SetPublisher(pub)
	paymentHandler := handlers.NewPaymentHandler(orderRepo, simWebhookSecret)
	paymentHandler.SetPublisher(pub)
	riderHandler := handlers.NewRiderHandler(dispatchRepo)
	riderHandler.SetPublisher(pub)

	router.GET("/health", handlers.Health(pool))
	router.POST("/api/eval/actors", evalHandler.CreateActors)
	router.POST("/api/payments/webhook", paymentHandler.HandleWebhook)

	authed := router.Group("/api", middleware.Auth(tm))
	authed.POST("/orders", middleware.RequireCustomer(), orderHandler.CreateOrder)
	authed.POST("/orders/:id/status", orderHandler.UpdateOrderStatus)
	authed.GET("/orders/:id", orderHandler.GetOrder)
	authed.POST("/riders/:id/location", riderHandler.UpdateLocation)
	authed.GET("/riders/:id/offers", riderHandler.ListOffers)
	authed.POST("/riders/:id/offers/:offerId/accept", riderHandler.AcceptOffer)

	srv := httptest.NewServer(router)
	defer srv.Close()

	httpClient := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        200,
			MaxIdleConnsPerHost: 200,
		},
	}

	baseLat, baseLng := uniqueSimCenter(uuid.New())
	log.Printf("starting simulation: riders=%d orders=%d duration=%s capacity=%d workers=%d center=(%.2f,%.2f)",
		cfg.numRiders, cfg.numOrders, cfg.duration, cfg.riderCap, cfg.workerCount, baseLat, baseLng)

	// Provision actors via the real evaluator endpoint.
	actorReq := fmt.Sprintf(`{"riders":%d,"restaurants":%d,"customers":%d,"near":{"lat":%f,"lng":%f},"rider_capacity":%d}`,
		cfg.numRiders, cfg.numRestaurants, cfg.numCustomers, baseLat, baseLng, cfg.riderCap)
	var actors handlers.CreateActorsResponse
	if status, body, err := doHTTP(httpClient, http.MethodPost, srv.URL+"/api/eval/actors", "", nil, []byte(actorReq)); err != nil || status != http.StatusCreated {
		return fmt.Errorf("create eval actors failed: status=%d err=%v body=%s", status, err, string(body))
	} else if err := json.Unmarshal(body, &actors); err != nil {
		return fmt.Errorf("decode eval actors: %w", err)
	}

	userIDs := make([]uuid.UUID, 0, len(actors.Riders)+len(actors.Restaurants)+len(actors.Customers))
	var orderIDsMu sync.Mutex
	orderIDs := make([]uuid.UUID, 0, cfg.numOrders)
	orderRestToken := make(map[string]string, cfg.numOrders)
	orderStartTime := make(map[string]time.Time, cfg.numOrders)

	var cleanupOnce sync.Once
	var cleanupErr error
	runCleanup := func() error {
		if !cfg.cleanup {
			return nil
		}
		cleanupOnce.Do(func() {
			// Use a fresh context so cleanup still runs even if ctx was already cancelled.
			cleanupCtx, c := context.WithTimeout(context.Background(), 60*time.Second)
			defer c()
			orderIDsMu.Lock()
			ordersSnapshot := make([]uuid.UUID, len(orderIDs))
			copy(ordersSnapshot, orderIDs)
			orderIDsMu.Unlock()

			cleanupErr = runAndLogCleanup(cleanupCtx, pool, ordersSnapshot, userIDs, log.Default())
		})
		return cleanupErr
	}

	// Register cleanup immediately after actors are created so every subsequent exit path cleans up.
	if cfg.cleanup {
		defer func() {
			retErr = finalizeWithCleanup(retErr, runCleanup)
		}()
	}

	riderTokenByID := make(map[string]string, len(actors.Riders))
	for _, r := range actors.Riders {
		uid, err := uuid.Parse(r.ID)
		if err != nil {
			return fmt.Errorf("parse rider id %q: %w", r.ID, err)
		}
		userIDs = append(userIDs, uid)
		riderTokenByID[r.ID] = r.Token
	}
	for _, rs := range actors.Restaurants {
		uid, err := uuid.Parse(rs.ID)
		if err != nil {
			return fmt.Errorf("parse restaurant id %q: %w", rs.ID, err)
		}
		userIDs = append(userIDs, uid)
	}
	for _, c := range actors.Customers {
		uid, err := uuid.Parse(c.ID)
		if err != nil {
			return fmt.Errorf("parse customer id %q: %w", c.ID, err)
		}
		userIDs = append(userIDs, uid)
	}

	metrics := &simMetrics{}
	startAll := time.Now()

	// Start concurrent dispatch workers.
	dispatchRunner := repository.NewDispatchRunner(dispatchRepo, repository.DispatchOptions{
		RadiusKM:   cfg.radiusKM,
		StaleAfter: dispatch.DefaultRiderStaleAfter,
		OfferTTL:   dispatch.DefaultOfferTTL,
		RetryDelay: 2 * time.Second,
	})
	workerCtx, stopWorkers := context.WithCancel(ctx)
	var workerWG sync.WaitGroup
	riderCtx, stopRiders := context.WithCancel(ctx)
	var riderWG sync.WaitGroup

	// Stop background goroutines before deferred cleanup executes (LIFO order).
	var bgStopOnce sync.Once
	stopBackground := func() {
		bgStopOnce.Do(func() {
			stopRiders()
			stopWorkers()
			riderWG.Wait()
			workerWG.Wait()
		})
	}
	defer stopBackground()

	for w := 0; w < cfg.workerCount; w++ {
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			worker := dispatch.NewWorker(dispatchRunner, dispatch.WorkerConfig{
				PollInterval: cfg.pollInterval,
				BatchSize:    cfg.batchSize,
			}, log.New(io.Discard, "", 0))
			worker.Run(workerCtx)
		}()
	}

	// Start rider simulators (location heartbeat + offer polling + acceptance + pickup/delivery).
	for i, r := range actors.Riders {
		riderWG.Add(1)
		go func(idx int, rider handlers.EvalRiderResponse) {
			defer riderWG.Done()
			// Stagger initial poll slightly to avoid a thundering herd.
			select {
			case <-riderCtx.Done():
				return
			case <-time.After(time.Duration(idx%50) * 25 * time.Millisecond):
			}

			locTicker := time.NewTicker(15 * time.Second)
			offerTicker := time.NewTicker(cfg.riderPollInterval)
			defer locTicker.Stop()
			defer offerTicker.Stop()

			lat := baseLat + float64(idx%10-5)*0.002
			lng := baseLng + float64(idx/10-5)*0.002

			for {
				select {
				case <-riderCtx.Done():
					return
				case <-locTicker.C:
					payload := fmt.Sprintf(`{"lat":%f,"lng":%f}`, lat, lng)
					status, respBody, err := doHTTP(httpClient, http.MethodPost, srv.URL+"/api/riders/"+rider.ID+"/location", rider.Token, nil, []byte(payload))
					if err != nil || status != http.StatusOK {
						if riderCtx.Err() == nil {
							metrics.recordError("location", status, err, respBody)
						}
						continue
					}
					metrics.locationUpdates.Add(1)
				case <-offerTicker.C:
					metrics.offerPolls.Add(1)
					status, body, err := doHTTP(httpClient, http.MethodGet, srv.URL+"/api/riders/"+rider.ID+"/offers", rider.Token, nil, nil)
					if err != nil || status != http.StatusOK {
						if riderCtx.Err() == nil {
							metrics.recordError("list_offers", status, err, body)
						}
						continue
					}
					var offers handlers.RiderOffersResponse
					if err := json.Unmarshal(body, &offers); err != nil {
						metrics.recordError("decode_offers", status, err, body)
						continue
					}
					for _, o := range offers.Offers {
						t0 := time.Now()
						accStatus, accBody, err := doHTTP(httpClient, http.MethodPost, srv.URL+"/api/riders/"+rider.ID+"/offers/"+o.OfferID+"/accept", rider.Token, nil, nil)
						metrics.acceptLat.Record(time.Since(t0))
						if err != nil {
							metrics.recordError("accept", accStatus, err, accBody)
							continue
						}
						if accStatus == http.StatusConflict {
							metrics.offerAcceptConf.Add(1)
							continue
						}
						if accStatus != http.StatusOK {
							metrics.recordError("accept", accStatus, nil, accBody)
							continue
						}
						metrics.offerAcceptOK.Add(1)
						metrics.ordersAccepted.Add(1)

						// Transition PICKED_UP -> DELIVERED asynchronously to free rider capacity.
						orderID := o.OrderID
						riderTok := rider.Token
						go func() {
							t1 := time.Now()
							st1, body1, err1 := doHTTP(httpClient, http.MethodPost, srv.URL+"/api/orders/"+orderID+"/status", riderTok, nil, []byte(`{"status":"PICKED_UP"}`))
							metrics.statusLat.Record(time.Since(t1))
							if err1 != nil || st1 != http.StatusOK {
								metrics.recordError("picked_up", st1, err1, body1)
								return
							}
							metrics.ordersPickedUp.Add(1)

							time.Sleep(300 * time.Millisecond)

							t2 := time.Now()
							st2, body2, err2 := doHTTP(httpClient, http.MethodPost, srv.URL+"/api/orders/"+orderID+"/status", riderTok, nil, []byte(`{"status":"DELIVERED"}`))
							metrics.statusLat.Record(time.Since(t2))
							if err2 != nil || st2 != http.StatusOK {
								metrics.recordError("delivered", st2, err2, body2)
								return
							}
							metrics.ordersDelivered.Add(1)
							orderIDsMu.Lock()
							started, ok := orderStartTime[orderID]
							orderIDsMu.Unlock()
							if ok {
								metrics.e2eLat.Record(time.Since(started))
							}
						}()
					}
				}
			}
		}(i, r)
	}

	// Submit orders spread across cfg.duration.
	orderSem := make(chan struct{}, cfg.orderConcurrency)
	var orderWG sync.WaitGroup
	spacing := time.Duration(0)
	if cfg.numOrders > 1 && cfg.duration > 0 {
		spacing = cfg.duration / time.Duration(cfg.numOrders)
	}
	for i := 0; i < cfg.numOrders; i++ {
		if i > 0 && spacing > 0 {
			time.Sleep(spacing)
		}
		orderSem <- struct{}{}
		orderWG.Add(1)
		go func(idx int) {
			defer func() {
				<-orderSem
				orderWG.Done()
			}()
			cust := actors.Customers[idx%len(actors.Customers)]
			rest := actors.Restaurants[idx%len(actors.Restaurants)]
			lat := baseLat + float64(idx%20-10)*0.001
			lng := baseLng + float64((idx/20)%20-10)*0.001
			total := int64(250 + (idx%5)*50)

			started := time.Now()
			createBody := fmt.Sprintf(`{"restaurant_id":"%s","total":%d,"delivery_location":{"lat":%f,"lng":%f}}`, rest.ID, total, lat, lng)
			t0 := time.Now()
			st, respBody, err := doHTTP(httpClient, http.MethodPost, srv.URL+"/api/orders", cust.Token, map[string]string{"Idempotency-Key": "sim-" + uuid.NewString()}, []byte(createBody))
			metrics.createLat.Record(time.Since(t0))
			if err != nil || st != http.StatusCreated {
				metrics.recordError("create_order", st, err, respBody)
				return
			}
			var ord handlers.OrderResponse
			if err := json.Unmarshal(respBody, &ord); err != nil {
				metrics.recordError("decode_order", st, err, respBody)
				return
			}
			metrics.ordersCreated.Add(1)

			oid := uuid.MustParse(ord.ID)
			orderIDsMu.Lock()
			orderIDs = append(orderIDs, oid)
			orderRestToken[ord.ID] = rest.Token
			orderStartTime[ord.ID] = started
			orderIDsMu.Unlock()

			// Send signed payment webhook.
			hookBody := fmt.Sprintf(`{"id":"evt_sim_%s","type":"payment.succeeded","data":{"order_id":"%s","amount":%d}}`, uuid.NewString(), ord.ID, total)
			sig := payments.SignPayload(simWebhookSecret, time.Now().Unix(), []byte(hookBody))
			t1 := time.Now()
			hst, hBody, err := doHTTP(httpClient, http.MethodPost, srv.URL+"/api/payments/webhook", "", map[string]string{"X-Signature": sig}, []byte(hookBody))
			metrics.webhookLat.Record(time.Since(t1))
			if err != nil || hst != http.StatusOK {
				metrics.recordError("webhook", hst, err, hBody)
				return
			}
			metrics.ordersPaid.Add(1)

			// Restaurant ACCEPTED -> READY.
			t2 := time.Now()
			ast, aBody, err := doHTTP(httpClient, http.MethodPost, srv.URL+"/api/orders/"+ord.ID+"/status", rest.Token, nil, []byte(`{"status":"ACCEPTED"}`))
			metrics.statusLat.Record(time.Since(t2))
			if err != nil || ast != http.StatusOK {
				metrics.recordError("accepted", ast, err, aBody)
				return
			}
			t3 := time.Now()
			rst, rBody, err := doHTTP(httpClient, http.MethodPost, srv.URL+"/api/orders/"+ord.ID+"/status", rest.Token, nil, []byte(`{"status":"READY"}`))
			metrics.statusLat.Record(time.Since(t3))
			if err != nil || rst != http.StatusOK {
				metrics.recordError("ready", rst, err, rBody)
				return
			}
			metrics.ordersReady.Add(1)
		}(i)
	}

	orderWG.Wait()
	submissionsElapsed := time.Since(startAll)
	log.Printf("all %d order submissions completed at %s; waiting up to %s for dispatch/delivery drain...", cfg.numOrders, submissionsElapsed.Round(time.Millisecond), cfg.drainTimeout)

	// Wait up to cfg.drainTimeout for all ready orders to be delivered.
	drainDeadline := time.Now().Add(cfg.drainTimeout)
	for time.Now().Before(drainDeadline) {
		if metrics.ordersDelivered.Load() >= metrics.ordersReady.Load() {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	// Small grace wait for in-flight status transitions.
	time.Sleep(1 * time.Second)

	stopBackground()

	elapsed := time.Since(startAll)

	// Audit PostgreSQL invariants directly.
	var doubleAssign, dupOrderRiderOffers, dupPendingOffers, capacityOverflow, maxRiderActive int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM (
			SELECT order_id FROM order_assignments WHERE order_id = ANY($1) GROUP BY order_id HAVING COUNT(*) > 1
		) d`, orderIDs).Scan(&doubleAssign); err != nil {
		return fmt.Errorf("audit double assignments: %w", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM (
			SELECT order_id, rider_id FROM dispatch_offers WHERE order_id = ANY($1) GROUP BY order_id, rider_id HAVING COUNT(*) > 1
		) d`, orderIDs).Scan(&dupOrderRiderOffers); err != nil {
		return fmt.Errorf("audit duplicate (order,rider) offers: %w", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM (
			SELECT order_id FROM dispatch_offers WHERE order_id = ANY($1) AND status = 'PENDING' GROUP BY order_id HAVING COUNT(*) > 1
		) d`, orderIDs).Scan(&dupPendingOffers); err != nil {
		return fmt.Errorf("audit duplicate pending offers: %w", err)
	}
	for _, r := range actors.Riders {
		var load int
		if err := pool.QueryRow(ctx, `
			SELECT
				(SELECT COUNT(*) FROM orders WHERE assigned_rider_id = $1 AND status IN ('READY', 'PICKED_UP')) +
				(SELECT COUNT(*) FROM dispatch_offers WHERE rider_id = $1 AND status = 'PENDING' AND expires_at > clock_timestamp())`,
			uuid.MustParse(r.ID),
		).Scan(&load); err != nil {
			return fmt.Errorf("audit rider load: %w", err)
		}
		if load > maxRiderActive {
			maxRiderActive = load
		}
		if load > cfg.riderCap {
			capacityOverflow++
		}
	}

	var totalOffers, expiredOffers, acceptedOffers int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE status='EXPIRED'), COUNT(*) FILTER (WHERE status='ACCEPTED') FROM dispatch_offers WHERE order_id = ANY($1)`, orderIDs).
		Scan(&totalOffers, &expiredOffers, &acceptedOffers); err != nil {
		return fmt.Errorf("audit dispatch offer counts: %w", err)
	}

	cN, cP50, cP95, cMax := metrics.createLat.Summary()
	wN, wP50, wP95, wMax := metrics.webhookLat.Summary()
	sN, sP50, sP95, sMax := metrics.statusLat.Summary()
	aN, aP50, aP95, aMax := metrics.acceptLat.Summary()
	eN, eP50, eP95, eMax := metrics.e2eLat.Summary()

	readyCount := metrics.ordersReady.Load()
	deliveredCount := metrics.ordersDelivered.Load()
	undeliveredReady := readyCount - deliveredCount
	if undeliveredReady < 0 {
		undeliveredReady = 0
	}

	fmt.Println("=== TOMATO LIVE SCALE SIMULATION REPORT ===")
	fmt.Printf("Elapsed:                %s\n", elapsed.Round(time.Millisecond))
	fmt.Printf("Submissions elapsed:    %s\n", submissionsElapsed.Round(time.Millisecond))
	fmt.Printf("Config:                 riders=%d orders=%d target_duration=%s capacity=%d workers=%d batch_size=%d drain_timeout=%s\n", cfg.numRiders, cfg.numOrders, cfg.duration, cfg.riderCap, cfg.workerCount, cfg.batchSize, cfg.drainTimeout)
	fmt.Printf("Orders created:         %d\n", metrics.ordersCreated.Load())
	fmt.Printf("Orders paid:            %d\n", metrics.ordersPaid.Load())
	fmt.Printf("Orders READY:           %d\n", readyCount)
	fmt.Printf("Orders assigned:        %d\n", metrics.ordersAccepted.Load())
	fmt.Printf("Orders PICKED_UP:       %d\n", metrics.ordersPickedUp.Load())
	fmt.Printf("Orders DELIVERED:       %d\n", deliveredCount)
	fmt.Printf("Undelivered READY:      %d\n", undeliveredReady)
	fmt.Printf("Dispatch offers:        total=%d accepted=%d expired=%d\n", totalOffers, acceptedOffers, expiredOffers)
	fmt.Printf("Accept conflicts (409): %d\n", metrics.offerAcceptConf.Load())
	fmt.Printf("Rider location pings:   %d\n", metrics.locationUpdates.Load())
	fmt.Printf("Rider offer polls:      %d\n", metrics.offerPolls.Load())
	fmt.Printf("HTTP/App errors:        %d\n", metrics.errors.Load())
	fmt.Printf("Latencies (create):     n=%d p50=%s p95=%s max=%s\n", cN, cP50.Round(time.Millisecond), cP95.Round(time.Millisecond), cMax.Round(time.Millisecond))
	fmt.Printf("Latencies (webhook):    n=%d p50=%s p95=%s max=%s\n", wN, wP50.Round(time.Millisecond), wP95.Round(time.Millisecond), wMax.Round(time.Millisecond))
	fmt.Printf("Latencies (status):     n=%d p50=%s p95=%s max=%s\n", sN, sP50.Round(time.Millisecond), sP95.Round(time.Millisecond), sMax.Round(time.Millisecond))
	fmt.Printf("Latencies (accept):     n=%d p50=%s p95=%s max=%s\n", aN, aP50.Round(time.Millisecond), aP95.Round(time.Millisecond), aMax.Round(time.Millisecond))
	fmt.Printf("Latencies (e2e order):  n=%d p50=%s p95=%s max=%s\n", eN, eP50.Round(time.Millisecond), eP95.Round(time.Millisecond), eMax.Round(time.Millisecond))
	fmt.Println("--- Invariant Checks ---")
	fmt.Printf("Double assignments:             %d\n", doubleAssign)
	fmt.Printf("Duplicate (order,rider) offers: %d\n", dupOrderRiderOffers)
	fmt.Printf("Duplicate pending offers/order: %d\n", dupPendingOffers)
	fmt.Printf("Rider capacity overflows:       %d (max_active_remaining=%d cap=%d)\n", capacityOverflow, maxRiderActive, cfg.riderCap)

	if doubleAssign != 0 || dupOrderRiderOffers != 0 || dupPendingOffers != 0 || capacityOverflow != 0 {
		return errors.New("concurrency invariant violated")
	}
	if undeliveredReady > 0 {
		return fmt.Errorf("incomplete: %d READY order(s) remained undelivered after drain timeout %s (delivered=%d ready=%d)", undeliveredReady, cfg.drainTimeout, deliveredCount, readyCount)
	}
	return nil
}

func doHTTP(client *http.Client, method, url, bearerToken string, headers map[string]string, body []byte) (int, []byte, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	return resp.StatusCode, respBody, err
}

func uniqueSimCenter(runID uuid.UUID) (float64, float64) {
	h := fnv.New64a()
	_, _ = h.Write(runID[:])
	sum := h.Sum64()
	latSlot := sum % 60
	lngSlot := (sum / 60) % 120
	return -55.0 + float64(latSlot)*0.5, -155.0 + float64(lngSlot)*0.5
}

type sqlExecer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

type cleanupStep struct {
	table string
	sql   string
	ids   []uuid.UUID
}

func cleanupSimulationData(ctx context.Context, execer sqlExecer, orderIDs, userIDs []uuid.UUID) error {
	var steps []cleanupStep
	if len(orderIDs) > 0 {
		steps = append(steps,
			cleanupStep{table: "order_assignments", sql: `DELETE FROM order_assignments WHERE order_id = ANY($1)`, ids: orderIDs},
			cleanupStep{table: "dispatch_offers", sql: `DELETE FROM dispatch_offers WHERE order_id = ANY($1)`, ids: orderIDs},
			cleanupStep{table: "dispatch_jobs", sql: `DELETE FROM dispatch_jobs WHERE order_id = ANY($1)`, ids: orderIDs},
			cleanupStep{table: "order_idempotency_keys", sql: `DELETE FROM order_idempotency_keys WHERE order_id = ANY($1)`, ids: orderIDs},
			cleanupStep{table: "processed_webhook_events", sql: `DELETE FROM processed_webhook_events WHERE order_id = ANY($1)`, ids: orderIDs},
			cleanupStep{table: "orders", sql: `DELETE FROM orders WHERE id = ANY($1)`, ids: orderIDs},
		)
	}
	if len(userIDs) > 0 {
		steps = append(steps,
			cleanupStep{table: "riders", sql: `DELETE FROM riders WHERE user_id = ANY($1)`, ids: userIDs},
			cleanupStep{table: "users", sql: `DELETE FROM users WHERE id = ANY($1)`, ids: userIDs},
		)
	}

	var errs []error
	for _, step := range steps {
		if _, err := execer.Exec(ctx, step.sql, step.ids); err != nil {
			errs = append(errs, fmt.Errorf("cleanup %s: %w", step.table, err))
		}
	}
	return errors.Join(errs...)
}

func runAndLogCleanup(ctx context.Context, execer sqlExecer, orderIDs, userIDs []uuid.UUID, logger *log.Logger) error {
	if logger == nil {
		logger = log.Default()
	}
	if err := cleanupSimulationData(ctx, execer, orderIDs, userIDs); err != nil {
		logger.Printf("simulation cleanup failed (orders=%d users=%d): %v", len(orderIDs), len(userIDs), err)
		return err
	}
	logger.Printf("simulation cleanup completed (orders=%d users=%d)", len(orderIDs), len(userIDs))
	return nil
}

func finalizeWithCleanup(simErr error, cleanupFn func() error) error {
	if cleanupFn == nil {
		return simErr
	}
	cleanupErr := cleanupFn()
	if cleanupErr == nil {
		return simErr
	}
	wrappedCleanup := fmt.Errorf("simulation cleanup failed: %w", cleanupErr)
	if simErr == nil {
		return wrappedCleanup
	}
	return errors.Join(simErr, wrappedCleanup)
}
