// Command idp-cmi is the IDP CMI: Context, Memory & Knowledge Infrastructure (ADR-0001).
//
//	idp-cmi [serve]                          run the API and all background work in one process
//	idp-cmi api                              run the API alone (ADR-0001 D97); a worker has to run beside it
//	idp-cmi worker                           run the background work alone, with the ingest sandbox's file endpoint; no public listener.
//	                                         /healthz and /readyz are on IDP_METRICS_LISTEN, which it requires
//	idp-cmi migrate                          apply schema migrations (owner connection)
//	idp-cmi vector-index DIMS                HNSW indexes for vectors of that size (pgvector; owner connection, concurrent)
//	idp-cmi ensure-login USER                create/update a login role in idp_cmi_app; password from IDP_APP_DB_PASSWORD[_FILE]
//	idp-cmi seed-tenant SLUG [ID]            create a tenant, print TENANT_ID=<id>
//	idp-cmi dev-token TENANT SUBJECT ROLE..  print a development token (dev mode only)
//
// Environment:
//
//	IDP_DATABASE_URL             service connection (a member of idp_cmi_app, never a superuser)
//	IDP_MIGRATION_DATABASE_URL   schema owner connection (migrate, ensure-login, seed-tenant)
//	IDP_CMI_LISTEN               default 127.0.0.1:8550
//	IDP_CMI_CONFIG               optional YAML: embedding endpoint (ADR-0001 D11; embedding.query: its own endpoint for queries, D59), consolidation model (D15)
//	IDP_CMI_ORIGINALS_ENDPOINT   S3 endpoint for knowledge originals; unset leaves originals off
//	IDP_CMI_ORIGINALS_BUCKET     bucket (required when the endpoint is set)
//	IDP_CMI_ORIGINALS_ACCESS_KEY_FILE / IDP_CMI_ORIGINALS_SECRET_KEY_FILE
//	IDP_CMI_ORIGINALS_REGION     default us-east-1
//	IDP_CMI_ORIGINALS_SSE        "false" turns off SSE-S3 (default on)
//	IDP_CMI_ORIGINALS_CA_FILE    extra trusted CA (PEM) for an https endpoint
//	IDP_CMI_TEMP_DIR             writable scratch directory for downloads of originals (default: the OS temp directory; a read-only
//	                             root file system needs an emptyDir / tmpfs here); checked at start when originals are configured
//	IDP_CMI_ORIGINALS_TIMEOUT    timeout of one request to the store (default 2m)
//	                             The store is reached in the background: CMI starts without waiting for it, and
//	                             originals answer 503 until the bucket check has passed (20 s per attempt).
//	IDP_CMI_INGEST_LISTEN        the internal file endpoint for the ingest sandbox (ADR-0001 D62), a separate listener for the internal
//	                             network only; required with knowledge.conversion (config file). Never the API's address.
//	IDP_CMI_INGEST_TICKET_KEY_FILE   the key (at least 32 bytes) that signs and verifies the file endpoint's tickets; required with it
//	IDP_CMI_INGEST_TLS_CERT_FILE / IDP_CMI_INGEST_TLS_KEY_FILE   serve the file endpoint over HTTPS
//	IDP_CMI_SWEEP                expiry sweep interval (default 1m; 0 disables)
//	IDP_CMI_INGEST               background worker interval: connectors' processing (D16) and erasure purge (D20); default 10s, 0 disables
//	IDP_CMI_INSTANCE             lease owner name of this replica (default hostname)
//	IDP_DEV_MODE                 "true": HS256 development tokens
//	IDP_CMI_ISSUER / IDP_CMI_AUDIENCE   accepted tokens (default idp-cmi-dev / idp-cmi)
//	IDP_CMI_JWKS_URL             production keys; IDP_DEV_SECRET[_FILE] (>= 32 bytes) in dev mode instead
//	IDP_CMI_TENANT_CLAIM / IDP_CMI_ROLES_CLAIM   claims (default tenant_id / roles)
//	IDP_CMI_INGEST_ALLOW_PRIVATE "true": connectors may fetch from private addresses (default: only public ones, ADR-0001 D42)
//	IDP_CMI_FILESYSTEM_ROOT      the one directory filesystem connectors may read below (default: filesystem connectors are refused)
//	IDP_CMI_ALLOW_INSECURE_JWKS  "true": accept an http:// IDP_CMI_JWKS_URL (default: https only; plain http lets anyone on the path forge tokens)
//	IDP_DEV_ALLOW_REMOTE         "true": allow dev-mode (HS256) tokens on a non-loopback listener (default: refused)
//	IDP_CMI_TLS_CERT_FILE / IDP_CMI_TLS_KEY_FILE   serve HTTPS
//	IDP_IDENTITY_CA_FILE         extra trusted CAs for the JWKS endpoint
//	IDP_METRICS_LISTEN           serve Prometheus metrics (/metrics), /healthz and /readyz on this address; off when unset, except that
//	                             worker does not start without it
//	IDP_LOG_LEVEL                debug | info | warn | error
//	OTEL_EXPORTER_OTLP_ENDPOINT ...   OTLP/HTTP trace export (off without an endpoint)
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"idp-cmi/adapters/blob"
	"idp-cmi/adapters/identity"
	"idp-cmi/adapters/store/postgres"
	"idp-cmi/internal/api"
	"idp-cmi/internal/approvals"
	"idp-cmi/internal/config"
	"idp-cmi/internal/consolidate"
	cmictx "idp-cmi/internal/context"
	"idp-cmi/internal/convert"
	"idp-cmi/internal/embedding"
	"idp-cmi/internal/embedwire"
	"idp-cmi/internal/evaluation"
	"idp-cmi/internal/ingest"
	"idp-cmi/internal/ingestfiles"
	"idp-cmi/internal/mcpclient"
	"idp-cmi/internal/observability"
	"idp-cmi/internal/pdp"
	"idp-cmi/internal/rerank"
	"idp-cmi/internal/storemetrics"
	"idp-cmi/internal/ticket"
	"idp-cmi/internal/transport"
	"idp-cmi/internal/workload"
)

var version = "0.1.0-dev"

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func secret(key string) string {
	if v := env(key, ""); v != "" {
		return v
	}
	if f := env(key+"_FILE", ""); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return ""
}

func profile() identity.Profile {
	return identity.Profile{Issuer: env("IDP_CMI_ISSUER", "idp-cmi-dev"), Audience: env("IDP_CMI_AUDIENCE", "idp-cmi"), JWKSURL: env("IDP_CMI_JWKS_URL", ""),
		TenantClaim: env("IDP_CMI_TENANT_CLAIM", "tenant_id"), RolesClaim: env("IDP_CMI_ROLES_CLAIM", "roles")}
}

func main() {
	log := observability.NewLogger(os.Stdout, env("IDP_LOG_LEVEL", "info"))
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case formServe.name, formAPI.name, formWorker.name: // forms.go
		err = run(log, runForms[cmd])
	case "migrate":
		var applied []string
		applied, err = postgres.Migrate(context.Background(), env("IDP_MIGRATION_DATABASE_URL", ""))
		for _, a := range applied {
			fmt.Println("applied", a)
		}
	case "vector-index":
		if len(os.Args) < 3 {
			err = errors.New("usage: idp-cmi vector-index DIMS   (HNSW indexes for vectors of that size; IDP_VECTOR_INDEX_MEM, default 1GB)")
			break
		}
		dims, convErr := strconv.Atoi(os.Args[2])
		if convErr != nil {
			err = fmt.Errorf("DIMS: %w", convErr)
			break
		}
		err = postgres.CreateVectorIndex(context.Background(), env("IDP_MIGRATION_DATABASE_URL", ""), dims, env("IDP_VECTOR_INDEX_MEM", "1GB"), 0, 0)
	case "ensure-login":
		if len(os.Args) < 3 {
			err = errors.New("usage: idp-cmi ensure-login USER")
			break
		}
		err = postgres.EnsureLogin(context.Background(), env("IDP_MIGRATION_DATABASE_URL", ""), os.Args[2], secret("IDP_APP_DB_PASSWORD"))
	case "seed-tenant":
		if len(os.Args) < 3 {
			err = errors.New("usage: idp-cmi seed-tenant SLUG [ID]")
			break
		}
		id := ""
		if len(os.Args) > 3 {
			id = os.Args[3]
		}
		var out string
		if out, err = postgres.SeedTenant(context.Background(), env("IDP_MIGRATION_DATABASE_URL", ""), id, os.Args[2]); err == nil {
			fmt.Println("TENANT_ID=" + out)
		}
	case "dev-token":
		if len(os.Args) < 5 || env("IDP_DEV_MODE", "false") != "true" {
			err = errors.New("usage: idp-cmi dev-token TENANT SUBJECT ROLE... (dev mode only)")
			break
		}
		var tok string
		tok, err = identity.DevToken([]byte(secret("IDP_DEV_SECRET")), profile(), os.Args[3], os.Args[2], os.Args[4:], 12*time.Hour)
		fmt.Println(tok)
	default:
		err = fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil {
		log.Error(cmd+" failed", "error", err)
		os.Exit(1)
	}
}

func knowledgeOriginals() (*blob.S3, error) {
	endpoint := env("IDP_CMI_ORIGINALS_ENDPOINT", "")
	if endpoint == "" {
		return nil, nil
	}
	bucket := env("IDP_CMI_ORIGINALS_BUCKET", "")
	if bucket == "" || env("IDP_CMI_ORIGINALS_ACCESS_KEY_FILE", "") == "" || env("IDP_CMI_ORIGINALS_SECRET_KEY_FILE", "") == "" {
		return nil, errors.New("IDP_CMI_ORIGINALS_BUCKET, IDP_CMI_ORIGINALS_ACCESS_KEY_FILE and IDP_CMI_ORIGINALS_SECRET_KEY_FILE are required when IDP_CMI_ORIGINALS_ENDPOINT is set")
	}
	var timeout time.Duration
	if t := env("IDP_CMI_ORIGINALS_TIMEOUT", ""); t != "" {
		d, err := time.ParseDuration(t)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("IDP_CMI_ORIGINALS_TIMEOUT: %q is not a positive duration", t)
		}
		timeout = d
	}
	return blob.New(blob.Config{
		Endpoint: endpoint, Bucket: bucket, Region: env("IDP_CMI_ORIGINALS_REGION", "us-east-1"),
		AccessKeyFile: env("IDP_CMI_ORIGINALS_ACCESS_KEY_FILE", ""), SecretKeyFile: env("IDP_CMI_ORIGINALS_SECRET_KEY_FILE", ""),
		CAFile: env("IDP_CMI_ORIGINALS_CA_FILE", ""), Timeout: timeout,
		SSE: env("IDP_CMI_ORIGINALS_SSE", "true") != "false",
	})
}

// writable checks that a temporary file can be created in dir ("" = the OS temp directory) and removed again.
func writable(dir string) error {
	f, err := os.CreateTemp(dir, "cmi-probe-*")
	if err != nil {
		return err
	}
	_ = f.Close()
	return os.Remove(f.Name())
}

// tokenVerifier is what the API authenticates its callers with.
func tokenVerifier(log *slog.Logger) (*identity.Verifier, error) {
	identityTLS, err := transport.ClientTLS(env("IDP_IDENTITY_CA_FILE", ""), "", "")
	if err != nil {
		return nil, fmt.Errorf("IDP_IDENTITY_CA_FILE: %w", err)
	}
	prof := profile()
	switch {
	case prof.JWKSURL != "":
		if !strings.HasPrefix(prof.JWKSURL, "https://") && env("IDP_CMI_ALLOW_INSECURE_JWKS", "false") != "true" {
			return nil, errors.New("IDP_CMI_JWKS_URL must be https:// (over plain http anyone on the path can supply the signing keys); IDP_CMI_ALLOW_INSECURE_JWKS=true accepts http for a development network")
		}
		return identity.NewVerifier(prof, &identity.JWKS{URL: prof.JWKSURL, HTTP: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil, TLSClientConfig: identityTLS}}, TTL: 10 * time.Minute, MinRefresh: 30 * time.Second}), nil
	case devMode() && secret("IDP_DEV_SECRET") != "":
		if host, _, herr := net.SplitHostPort(env("IDP_CMI_LISTEN", "127.0.0.1:8550")); herr != nil || (host != "127.0.0.1" && host != "::1" && host != "localhost") {
			if env("IDP_DEV_ALLOW_REMOTE", "false") != "true" {
				return nil, errors.New("dev mode (HS256 tokens signed with a shared secret) on a non-loopback listener would let anyone with the secret act as any tenant: set IDP_DEV_ALLOW_REMOTE=true to accept that for a development network")
			}
			log.Warn("dev mode is on a non-loopback listener: anyone holding IDP_DEV_SECRET can mint tokens for any tenant and role", "listen", env("IDP_CMI_LISTEN", ""))
		}
		return identity.NewDevVerifier(prof, []byte(secret("IDP_DEV_SECRET")))
	}
	return nil, errors.New("configure IDP_CMI_JWKS_URL (or, in dev mode, IDP_DEV_SECRET)")
}

func devMode() bool { return env("IDP_DEV_MODE", "false") == "true" }

// every runs f at each tick of interval until ctx ends.
func every(ctx context.Context, interval time.Duration, f func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f()
		}
	}
}

// run runs the service in one of its forms (forms.go). It wires everything first and starts the loops after that, so that no loop sees
// a store that is still being set up.
func run(log *slog.Logger, form runForm) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	l := &launcher{form: form}
	metricsAddr := env("IDP_METRICS_LISTEN", "")
	if form.needsMetrics && metricsAddr == "" {
		return errors.New("IDP_METRICS_LISTEN is required: the " + form.name + " has no other listener, and its probes (/healthz, /readyz) are there")
	}
	tp, stopTracing, err := observability.Setup("idp-cmi", version, log)
	if err != nil {
		return err
	}
	defer func() {
		fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = stopTracing(fctx)
	}()
	var verifier *identity.Verifier
	l.wire(wireVerifier, func() { verifier, err = tokenVerifier(log) })
	if err != nil {
		return err
	}
	store, err := postgres.Open(ctx, env("IDP_DATABASE_URL", ""))
	if err != nil {
		return err
	}
	defer store.Close()
	store.Log = log
	store.RetryBackoff = 30 * time.Second // a failed erasure waits 30 s times its attempts before the worker tries it again (D82)
	var gate *blob.Gate
	if originals, err := knowledgeOriginals(); err != nil {
		return err
	} else if originals != nil {
		// the store is optional: the service does not wait for it (a store that is down or slow must not keep CMI from
		// starting); originals answer 503 until the bucket check passes, which is retried in the background
		if dir := env("IDP_CMI_TEMP_DIR", ""); dir != "" {
			store.TempDir = dir
		}
		if err := writable(store.TempDir); err != nil { // downloads are verified through a file there (the root file system is read-only)
			return fmt.Errorf("IDP_CMI_TEMP_DIR: downloads of originals need a writable temporary directory: %w", err)
		}
		gate = &blob.Gate{S3: originals}
		store.Originals = gate
	}

	metrics := observability.NewMetrics()
	metrics.GaugeFunc("idp_cmi_run_form", "1, labelled with the form this process runs in: serve (everything), api or worker.", []string{"form"}, func() []observability.LabeledValue {
		return []observability.LabeledValue{{Labels: []string{form.name}, Value: 1}}
	})
	storemetrics.Register(metrics, store)
	var metricsStopped <-chan error // nil, so never ready, where the form can do without the listener
	if metricsAddr != "" {
		ms, stopped, err := observability.ServeMetrics(metricsAddr, metrics, store.Pool.Ping, log)
		switch {
		case err == nil:
			defer ms.Close()
			if form.needsMetrics {
				metricsStopped = stopped
			}
		case form.needsMetrics:
			return fmt.Errorf("IDP_METRICS_LISTEN: %w", err)
		default:
			fmt.Fprintf(os.Stderr, "metrics listener: %v\n", err)
		}
	}

	sweep, err := time.ParseDuration(env("IDP_CMI_SWEEP", "1m"))
	if err != nil {
		return fmt.Errorf("IDP_CMI_SWEEP: %w", err)
	}
	ingestEvery, err := time.ParseDuration(env("IDP_CMI_INGEST", "10s"))
	if err != nil {
		return fmt.Errorf("IDP_CMI_INGEST: %w", err)
	}
	cfg, err := config.Load(env("IDP_CMI_CONFIG", ""))
	if err != nil {
		return fmt.Errorf("IDP_CMI_CONFIG: %w", err)
	}

	// ---- what requests and loops need, without a loop ----
	if k := cfg.Knowledge; k != nil { // ADR-0001 D55, D56
		store.Knowledge.IndexContext = k.IndexContext
		if k.PersonalQuotaDocuments != nil {
			store.Knowledge.PersonalQuotaDocuments = *k.PersonalQuotaDocuments
		}
		if k.PersonalQuotaBytes != nil {
			store.Knowledge.PersonalQuotaBytes = *k.PersonalQuotaBytes
		}
	}
	var conversion *config.Conversion
	if k := cfg.Knowledge; k != nil && k.Conversion != nil && k.Conversion.Enabled { // ADR-0001 D61 to D70
		conversion = k.Conversion
		l.wire(wireConversion, func() { err = wireConversionSettings(store, conversion) })
		if err != nil {
			return fmt.Errorf("knowledge.conversion: %w", err)
		}
	}
	var embed *embedwire.Result
	if cfg.Embedding != nil { // ADR-0001 D11
		if embed, err = wireEmbedding(log, l, store, metrics, cfg.Embedding); err != nil {
			return err
		}
	}
	var consolidator *consolidate.Consolidator
	if c := cfg.Consolidation; c != nil { // ADR-0001 D15
		tlsCfg, err := transport.ClientTLS(c.CAFile, "", "")
		if err != nil {
			return fmt.Errorf("consolidation: %w", err)
		}
		l.wire(wireConsolid, func() {
			consolidator = &consolidate.Consolidator{Store: store, Source: c.Source, Log: log, Model: &consolidate.OpenAIChat{BaseURL: c.BaseURL, ModelName: c.Model, APIKey: c.APIKey, Timeout: c.Timeout,
				HTTP: &http.Client{Transport: &http.Transport{Proxy: nil, TLSClientConfig: tlsCfg}}}}
		})
	}
	var ingester *ingest.Ingester
	l.wire(wireIngester, func() {
		// connectors fetch what a tenant administrator names: never a non-public address unless the operator allows it (D42)
		ingester = &ingest.Ingester{Store: store, Owner: instanceName(), Lease: time.Minute, Log: log, HTTP: ingest.NewHTTPClient(env("IDP_CMI_INGEST_ALLOW_PRIVATE", "false") == "true"), FilesystemRoot: env("IDP_CMI_FILESYSTEM_ROOT", "")}
	})
	var srv *http.Server
	if form.has(partAPI) {
		a, err := newAPI(log, cfg, store, metrics, verifier, embed)
		if err != nil {
			return err
		}
		a.Consolidator, a.Ingester = consolidator, ingester
		srv = &http.Server{Addr: env("IDP_CMI_LISTEN", "127.0.0.1:8550"), Handler: observability.HTTPMiddleware(tp, "idp-cmi/api", a.Handler()),
			ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second}
		if cert := env("IDP_CMI_TLS_CERT_FILE", ""); cert != "" {
			if srv.TLSConfig, err = transport.ServerTLS(cert, env("IDP_CMI_TLS_KEY_FILE", "")); err != nil {
				return fmt.Errorf("TLS: %w", err)
			}
		}
	}
	var importer *postgres.ImportWorker
	if form.has(partImport) && store.Originals != nil { // the import of archives (D81): the archive waits in the object store, so there has to be one
		importer = &postgres.ImportWorker{Store: store, Owner: instanceName(), Log: log}
		if v := env("IDP_CMI_IMPORT_MEMORY_BYTES", ""); v != "" { // what the worker may hold for an archive and its entry (default 512 MiB)
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 1 {
				return fmt.Errorf("IDP_CMI_IMPORT_MEMORY_BYTES: want a number of bytes")
			}
			importer.Budget = postgres.NewByteBudget(n)
		}
	}

	// ---- the loops and the listeners ----
	if conversion != nil && form.has(partConversion) { // first: it is the one that can still refuse to start
		stopConversion, err := startConversion(ctx, log, store, metrics, conversion, instanceName())
		if err != nil {
			return fmt.Errorf("knowledge.conversion: %w", err)
		}
		l.started = append(l.started, partConversion)
		defer stopConversion()
	}
	if gate != nil {
		l.loop(partGate, func() { gate.Run(ctx, log, 30*time.Second) })
		log.Info("knowledge originals configured; reaching the store in the background", "endpoint", env("IDP_CMI_ORIGINALS_ENDPOINT", ""), "bucket", env("IDP_CMI_ORIGINALS_BUCKET", ""))
	}
	if sweep > 0 && form.has(partSweep) {
		pendingTTL := cfg.PendingTTLValue() // ADR-0001 D95: versions that wait for their original and see nothing for this long are withdrawn
		expired := metrics.Counter("idp_cmi_pending_expired_total", "Versions waiting for their original that were withdrawn after pendingTTL without activity.")
		l.loop(partSweep, func() {
			every(ctx, sweep, func() {
				if n, err := store.Sweep(ctx); err != nil && ctx.Err() == nil {
					log.Warn("expiry sweep failed", "error", err)
				} else if n > 0 {
					log.Info("expired content", "rows", n)
				}
				if n, err := store.ReapPending(ctx, pendingTTL); err != nil && ctx.Err() == nil {
					log.Warn("withdrawing the versions that wait for their original failed", "error", err)
				} else if n > 0 {
					expired.Add(float64(n))
					log.Info("withdrew versions that waited too long for their original", "versions", n)
				}
			})
		})
	}
	if importer != nil {
		l.loop(partImport, func() { importer.Run(ctx) })
	}
	if embed != nil {
		if embed.Guard != nil {
			l.loop(partQueryProbe, func() { embed.Guard.Run(ctx) }) // does not hold up the start
		}
		if form.has(partProjection) {
			workersDone := make(chan struct{})
			l.loop(partProjection, func() { // ADR-0001 D26, D79: projection and backfill are two loops, so a long backfill never delays the projection
				defer close(workersDone)
				store.RunEmbeddingWorkers(ctx, postgres.EmbeddingWorkers{Interval: cfg.Embedding.Backfill, ProjectLimit: 200, BackfillLimit: 100,
					Done: func(kind string, n int, err error) {
						switch {
						case err != nil:
							log.Warn("embedding "+kind+" failed", "error", err)
						case n > 0 && kind == "project":
							log.Info("projected events", "events", n, "model", embed.Documents.Model())
						case n > 0:
							log.Info("embedded rows", "rows", n, "model", embed.Documents.Model())
						}
					}})
			})
			defer func() { stop(); <-workersDone }() // both loops stop with the process
		}
	}
	if consolidator != nil && cfg.Consolidation.Interval > 0 {
		l.loop(partConsolidation, func() {
			every(ctx, cfg.Consolidation.Interval, func() {
				if s, err := consolidator.RunAll(ctx); err != nil && ctx.Err() == nil {
					log.Warn("consolidation failed", "error", err)
				} else if s != nil && s.Groups > 0 {
					log.Info("consolidated memory", "groups", s.Groups, "created", s.Created, "rejected", s.Rejected, "failed", s.Failed)
				}
			})
		})
	}
	if ingestEvery > 0 { // ADR-0001 D16
		l.loop(partConnectors, func() {
			every(ctx, ingestEvery, func() {
				if _, err := ingester.SyncDue(ctx); err != nil && ctx.Err() == nil {
					log.Warn("connector sync failed", "error", err)
				}
				if n, err := ingester.Once(ctx, 20); err != nil && ctx.Err() == nil {
					log.Warn("ingestion failed", "error", err)
				} else if n > 0 {
					log.Info("ingested documents", "jobs", n)
				}
				if n, err := store.PurgeAll(ctx, 5); err != nil && ctx.Err() == nil { // ADR-0001 D20
					log.Warn("erasure purge failed", "error", err)
				} else if n > 0 {
					log.Info("purged erasures", "erasures", n)
				}
			})
		})
	}
	if srv == nil {
		l.report(log)
		select {
		case err := <-metricsStopped:
			return fmt.Errorf("the metrics listener stopped, and with it the probes: %w", err)
		case <-ctx.Done():
		}
		if !l.wait(20 * time.Second) { // what is cut off is taken up again when its lease runs out
			log.Warn("background work was still running 20 s after the stop")
		}
		return nil
	}
	errc := make(chan error, 1)
	useTLS := srv.TLSConfig != nil // read before the server runs: serving sets the field, with or without a certificate
	l.loop(partAPI, func() {
		if useTLS {
			errc <- srv.ListenAndServeTLS("", "")
		} else {
			errc <- srv.ListenAndServe()
		}
	})
	l.report(log)
	log.Info("idp-cmi listening", "addr", srv.Addr, "devMode", devMode(), "tls", useTLS, "sweep", sweep.String(), "embedding", embed != nil, "consolidation", consolidator != nil, "ingest", ingestEvery.String(), "pdp", cfg.Authorization != nil && cfg.Authorization.PDP != nil)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}

// wireEmbedding builds the embedders (D11, D37, D59) and gives the store the one for documents. It starts nothing: the probe is run's.
func wireEmbedding(log *slog.Logger, l *launcher, store *postgres.Store, metrics *observability.Metrics, e *config.Embedding) (*embedwire.Result, error) {
	tlsCfg, err := transport.ClientTLS(e.CAFile, "", "")
	if err != nil {
		return nil, fmt.Errorf("embedding: %w", err)
	}
	documents := &embedding.OpenAI{BaseURL: e.BaseURL, ModelName: e.Model, APIKey: e.APIKey, Dimensions: e.Dimensions, Timeout: e.Timeout,
		HTTP: &http.Client{Transport: &http.Transport{Proxy: nil, TLSClientConfig: tlsCfg}}}
	queries := l.form.has(wireQueries)
	if queries && (e.Floor == 0 || e.LexicalBlend == 0) { // D37: the built-in values are the legacy ones, right for no model in particular
		log.Warn("embedding.floor or embedding.lexicalBlend is not set: using the legacy relevance (floor 0.35, the larger of lexical and semantic); the cosine scale differs between models, so calibrate yours (tests/eval, ADR-0001 D37)",
			"floor", e.Floor, "lexicalBlend", e.LexicalBlend, "model", e.Model)
	}
	var queryBase embedding.Embedder
	if q := e.Query; q != nil && queries { // D59: queries have an endpoint of their own, guarded by a probe against the main one
		queryBase = &embedding.OpenAI{BaseURL: q.BaseURL, ModelName: e.Model, APIKey: q.APIKey, Dimensions: e.Dimensions, Timeout: q.Timeout,
			HTTP: &http.Client{Transport: &http.Transport{Proxy: nil, TLSClientConfig: tlsCfg}}}
	}
	wired := embedwire.Build(embedwire.Options{Config: e, Main: documents, Query: queryBase, Store: store, Metrics: metrics, Log: log, DocumentsOnly: !queries})
	l.wire(wireQueries, func() {}) // the resolver takes it from the result (newAPI)
	l.wire(wireDocuments, func() {
		store.Embedder = wired.Documents
		store.MaxMemoryTokens = e.MaxMemoryTokens
		store.WriteEmbedTimeout = e.WriteTimeout
		store.OnEmbedFailure = wired.Failure // the same count as storemetrics.Register's
		// D80: the lease of a projection claim covers one embedding pass: ten times one call's timeout (the default 30 s is what
		// OpenAI applies when embedding.timeout is 0), and at least ten minutes. A lease that runs out early only means a second
		// worker embeds the same events again, which the write guards and the claim token make harmless
		callTimeout := e.Timeout
		if callTimeout <= 0 {
			callTimeout = 30 * time.Second
		}
		store.ClaimLease = max(10*time.Minute, 10*callTimeout)
	})
	return wired, nil
}

// newAPI builds the API and what only it needs: the resolver, the reranker, the policy decision point, the approvals, the limits.
func newAPI(log *slog.Logger, cfg *config.File, store *postgres.Store, metrics *observability.Metrics, verifier *identity.Verifier, embed *embedwire.Result) (*api.API, error) {
	resolver := &cmictx.Resolver{Store: store, Log: log}
	if e := cfg.Embedding; e != nil {
		resolver.Embedder = embed.Queries
		resolver.SemanticFloor, resolver.MemoryFloor, resolver.Blend = e.Floor, e.MemoryFloor, e.LexicalBlend
	}
	if rr := cfg.Rerank; rr != nil { // ADR-0001 D39
		tlsCfg, err := transport.ClientTLS(rr.CAFile, "", "")
		if err != nil {
			return nil, fmt.Errorf("rerank: %w", err)
		}
		resolver.Reranker = &rerank.Client{URL: rr.URL, Style: rr.Style, ModelName: rr.Model, APIKey: rr.APIKey, Timeout: rr.Timeout,
			HTTP: &http.Client{Transport: &http.Transport{Proxy: nil, TLSClientConfig: tlsCfg}}}
		resolver.RerankTop, resolver.RerankFloor = rr.Top, rr.Floor
	}
	a := &api.API{Store: store, Auth: verifier, Resolver: resolver, Log: log, Metrics: metrics, Version: version, Evaluator: &evaluation.Suite{Store: store, Resolver: resolver}, PDPOnError: "deny"}
	if au := cfg.Authorization; au != nil && au.PDP != nil { // ADR-0001 D23
		tlsCfg, err := transport.ClientTLS(au.PDP.CAFile, "", "")
		if err != nil {
			return nil, fmt.Errorf("authorization.pdp: %w", err)
		}
		a.PDP = &pdp.Client{URL: au.PDP.URL, Timeout: au.PDP.Timeout, HTTP: &http.Client{Transport: &http.Transport{Proxy: nil, TLSClientConfig: tlsCfg}}}
		a.PDPOnError = au.PDP.OnError
	}
	if au := cfg.Authorization; au != nil && au.Approvals != nil { // ADR-0001 D30
		tlsCfg, err := transport.ClientTLS(au.Approvals.CAFile, "", "")
		if err != nil {
			return nil, err
		}
		a.Approvals = &approvals.Client{URL: au.Approvals.URL, Timeout: au.Approvals.Timeout, HTTP: &http.Client{Transport: &http.Transport{Proxy: nil, TLSClientConfig: tlsCfg}}}
	}
	if l := cfg.Limits; l != nil {
		a.Limits = *l
	}
	if v := env("IDP_CMI_IMPORT_UPLOAD_BYTES", ""); v != "" { // the archives being received at once (D81), apart from the originals' budget
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("IDP_CMI_IMPORT_UPLOAD_BYTES: want a number of bytes")
		}
		a.MaxImportBytesInFlight = n
	}
	if k := cfg.Knowledge; k != nil {
		if k.MaxInFlightUploadBytes != nil {
			if err := api.ValidateUploadBudget(*k.MaxInFlightUploadBytes); err != nil {
				return nil, fmt.Errorf("IDP_CMI_CONFIG: %w", err)
			}
			a.MaxUploadBytesInFlight = *k.MaxInFlightUploadBytes
		}
		if k.MaxConcurrentDownloads != nil {
			a.MaxConcurrentDownloads = *k.MaxConcurrentDownloads
		}
		if k.MaxDownloadsPerCaller != nil {
			a.MaxDownloadsPerCaller = *k.MaxDownloadsPerCaller
		}
		a.TransferTimeout = k.TransferTimeout
	}
	return a, nil
}

// instanceName is this replica's name (the lease owner).
func instanceName() string {
	instance := env("IDP_CMI_INSTANCE", "")
	if instance == "" {
		instance, _ = os.Hostname()
	}
	return instance
}

// wireConversionSettings turns the conversion on for the store: from here an upload of a PDF or Office original queues a job. It starts
// nothing, so it is all a process needs that takes uploads and leaves the converting to another.
func wireConversionSettings(store *postgres.Store, c *config.Conversion) error {
	if store.Originals == nil {
		return errors.New("originals must be configured (IDP_CMI_ORIGINALS_ENDPOINT): the originals are what is converted")
	}
	store.Conversion = postgres.ConversionSettings{Enabled: true, MaxAttempts: c.MaxAttempts, Lease: c.Lease, SandboxConcurrency: c.SandboxConcurrency}
	return nil
}

// startConversion starts what the conversion of originals needs (ADR-0001 D62, D63): the file endpoint for the ingest sandbox on
// its own listener, and the worker that takes the jobs and calls the sandbox through the system gateway. The returned function
// stops the endpoint.
func startConversion(ctx context.Context, log *slog.Logger, store *postgres.Store, metrics *observability.Metrics, c *config.Conversion, instance string) (func(), error) {
	if err := wireConversionSettings(store, c); err != nil { // run has set them already; said again so that this never runs without
		return nil, err
	}
	listen := env("IDP_CMI_INGEST_LISTEN", "")
	if listen == "" {
		return nil, errors.New("IDP_CMI_INGEST_LISTEN is required (the internal file endpoint for the ingest sandbox)")
	}
	if listen == env("IDP_CMI_LISTEN", "127.0.0.1:8550") {
		return nil, errors.New("IDP_CMI_INGEST_LISTEN must not be the API's address: the file endpoint is for the internal network only")
	}
	keyFile := env("IDP_CMI_INGEST_TICKET_KEY_FILE", "")
	if keyFile == "" {
		return nil, errors.New("IDP_CMI_INGEST_TICKET_KEY_FILE is required (the key that signs the file endpoint's tickets)")
	}
	key, err := readTicketKey(keyFile)
	if err != nil {
		return nil, fmt.Errorf("IDP_CMI_INGEST_TICKET_KEY_FILE: %w", err)
	}
	for name, u := range map[string]string{"endpointUrl": c.EndpointURL, "gatewayUrl": c.GatewayURL, "tokenUrl": c.TokenURL} {
		if strings.HasPrefix(u, "http://") { // allowed for a development network; a ticket, a token and the documents travel in the clear
			log.Warn("conversion: "+name+" is plain http; use https outside a development network", name, u)
		}
	}
	if _, err := os.ReadFile(c.ClientSecretFile); err != nil {
		return nil, fmt.Errorf("clientSecretFile: %w", err)
	}
	if err := mcpclient.CheckEndpoint(c.GatewayURL); err != nil {
		return nil, err
	}
	gwTLS, err := transport.ClientTLS(c.CAFile, "", "")
	if err != nil {
		return nil, fmt.Errorf("caFile: %w", err)
	}
	tokTLS, err := transport.ClientTLS(c.TokenCAFile, "", "")
	if err != nil {
		return nil, fmt.Errorf("tokenCaFile: %w", err)
	}
	tokens := &workload.TokenSource{TokenURL: c.TokenURL, ClientID: c.ClientID, SecretFile: c.ClientSecretFile, Scope: c.Scope,
		HTTP: workload.NewHTTPClient(15*time.Second, &http.Transport{Proxy: nil, TLSClientConfig: tokTLS})}
	gateway := &mcpclient.Client{Endpoint: c.GatewayURL, Tokens: tokens, Info: mcpclient.ClientInfo{Name: "idp-cmi", Version: version},
		HTTP: mcpclient.NewHTTPClient(c.CallTimeout, &http.Transport{TLSClientConfig: gwTLS})}
	handler := &ingestfiles.Handler{Backend: store, Log: log, MaxResult: c.MaxResultBytes, MaxReads: c.MaxConcurrentReads,
		Verifier: &ticket.Verifier{Key: key, Audience: c.EndpointURL}}
	outcomes := metrics.Counter("idp_cmi_conversions_total", "Attempts to convert an original to text, by how they ended (succeeded, truncated, retry, failed) and the error code.", "outcome", "code")
	worker := &convert.Worker{Store: store, Gateway: gateway, Signer: &ticket.Signer{Key: key, Audience: c.EndpointURL, TTL: c.TicketTTL},
		WorkloadTenant: c.WorkloadTenant, WorkloadSubject: c.WorkloadSubject, ToolPrefix: c.ToolPrefix, Owner: instance,
		Concurrency: c.Concurrency, Interval: c.Interval, RunSeconds: c.RunSeconds, JobTimeout: c.JobTimeout, MaxResult: c.MaxResultBytes, Log: log,
		Finished: func(outcome, code string) { outcomes.Inc(outcome, code) }}
	srv := &http.Server{Addr: listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 10 * time.Minute, WriteTimeout: 10 * time.Minute, IdleTimeout: 2 * time.Minute}
	if cert := env("IDP_CMI_INGEST_TLS_CERT_FILE", ""); cert != "" {
		if srv.TLSConfig, err = transport.ServerTLS(cert, env("IDP_CMI_INGEST_TLS_KEY_FILE", "")); err != nil {
			return nil, fmt.Errorf("IDP_CMI_INGEST_TLS_*: %w", err)
		}
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, err
	}
	go func() {
		var err error
		if srv.TLSConfig != nil {
			err = srv.ServeTLS(ln, "", "")
		} else {
			err = srv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("the file endpoint for the ingest sandbox stopped", "error", err)
		}
	}()
	wctx, stopWorker := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); worker.Run(wctx) }()
	log.Info("conversion of originals is on", "fileEndpoint", listen, "audience", c.EndpointURL, "gateway", c.GatewayURL, "concurrency", c.Concurrency)
	return func() {
		stopWorker()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
		}
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}, nil
}

// readTicketKey reads the ticket key and refuses one that is readable by the group or others, too short, or too regular to be a
// secret (fewer than 16 distinct bytes: all the same byte, a repeated word).
func readTicketKey(file string) ([]byte, error) {
	st, err := os.Stat(file)
	if err != nil {
		return nil, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s is readable by the group or others (mode %o); make it 0600 or 0400", file, st.Mode().Perm())
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	key := []byte(strings.TrimSpace(string(raw)))
	if err := ticket.CheckKey(key); err != nil {
		return nil, err
	}
	var seen [256]bool
	distinct := 0
	for _, b := range key {
		if !seen[b] {
			seen[b] = true
			distinct++
		}
	}
	if distinct < 16 {
		return nil, fmt.Errorf("the key has only %d distinct bytes: use random bytes (for example: openssl rand -hex 32)", distinct)
	}
	return key, nil
}
