package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"pancakes-harness/internal/assembler"
	"pancakes-harness/internal/audit"
	"pancakes-harness/internal/backend"
	"pancakes-harness/internal/backend/xs"
	"pancakes-harness/internal/dream"
	"pancakes-harness/internal/eventlog"
	"pancakes-harness/internal/hermes"
	"pancakes-harness/internal/memory"
	"pancakes-harness/internal/metrics"
	"pancakes-harness/internal/model"
	"pancakes-harness/internal/preprocess"
	"pancakes-harness/internal/router"
	"pancakes-harness/internal/runtime"
	"pancakes-harness/internal/server"
	"pancakes-harness/internal/tooling"
	"pancakes-harness/internal/tools"
)

const (
	envModelMode       = "HARNESS_MODEL_MODE"
	envModelEndpoint   = "HARNESS_MODEL_ENDPOINT"
	envModelAuthHeader = "HARNESS_MODEL_AUTH_HEADER"
	envModelAuthKey    = "HARNESS_MODEL_AUTH_KEY"
	envModelBearer     = "HARNESS_MODEL_BEARER_TOKEN"
	envModelTimeout    = "HARNESS_MODEL_TIMEOUT"
	envOllamaEndpoint  = "HARNESS_OLLAMA_ENDPOINT"
	envOllamaModel     = "HARNESS_OLLAMA_MODEL"
	envBackendMode     = "HARNESS_BACKEND_MODE"
	envSessionID       = "HARNESS_SESSION_ID"
	envBranchID        = "HARNESS_BRANCH_ID"
	envXSCommand       = "HARNESS_XS_COMMAND"
	envServeBind       = "HARNESS_SERVE_BIND"
	envServePort       = "HARNESS_SERVE_PORT"

	// New v0.3.0 env vars
	envDreamEnabled        = "DREAM_ENABLED"
	envDreamInactivityHrs  = "DREAM_INACTIVITY_HOURS"
	envDreamMinSessions    = "DREAM_MIN_SESSIONS"
	envDreamTopicDir       = "DREAM_TOPIC_DIR"
	envMaxTokensPerConsult = "MAX_TOKENS_PER_CONSULT"
	envAutoTerminateAudit  = "AUTO_TERMINATE_ON_AUDIT_COMPLETE"
	envMemoryIndexSize     = "MEMORY_INDEX_SIZE"
	envCompactionTurns     = "COMPACTION_TURNS"
	envCompactionRatio     = "COMPACTION_RATIO"
	envPreprocessMode      = "HARNESS_PREPROCESS"
	envNeedlePython        = "NEEDLE_PYTHON"
	envNeedleBridge        = "NEEDLE_BRIDGE"

	// v0.4.0 router unit env vars (independent of inference)
	envRouterMode             = "HARNESS_ROUTER_MODE"
	envRouterTaskfile         = "HARNESS_ROUTER_TASKFILE"
	envRouterCommands         = "HARNESS_ROUTER_COMMANDS"
	envHermesPaid             = "HARNESS_HERMES_ALLOW_PAID"
	envHermesDecision         = "HARNESS_HERMES_DECISION"
	envHermesMaxRequests      = "HARNESS_HERMES_MAX_REQUESTS"
	envRouterTools            = "HARNESS_ROUTER_TOOLS"
	envRouterDecisionEndpoint = "HARNESS_ROUTER_DECISION_ENDPOINT"
	envRouterCallerEndpoint   = "HARNESS_ROUTER_CALLER_ENDPOINT"
	envRouterJevBin           = "HARNESS_ROUTER_JEV_BIN"
	envRouterJevProvider      = "HARNESS_ROUTER_JEV_PROVIDER"
	envRouterNeedleEngine     = "HARNESS_ROUTER_NEEDLE_ENGINE"
	envRouterNeedleWeights    = "HARNESS_ROUTER_NEEDLE_WEIGHTS"
	envRouterReplay           = "HARNESS_ROUTER_REPLAY"
	envRouterMinProb          = "HARNESS_ROUTER_MIN_PROB"
	envRouterMinMargin        = "HARNESS_ROUTER_MIN_MARGIN"
	envRouterAllowWrite       = "HARNESS_ROUTER_ALLOW_WRITE"
	envRouterAuthHeader       = "HARNESS_ROUTER_AUTH_HEADER"
	envRouterAuthKey          = "HARNESS_ROUTER_AUTH_KEY"
	envRouterBearer           = "HARNESS_ROUTER_BEARER_TOKEN"
)

var (
	errEmptyPrompt           = errors.New("prompt is required (provide argv text or stdin)")
	errConflictingAuth       = errors.New("set either auth key/header or bearer token, not both")
	errUnsupportedModelMode  = errors.New("unsupported model mode")
	errUnsupportedBackend    = errors.New("unsupported backend mode")
	errUnsupportedPreprocess = errors.New("unsupported preprocess mode")
	errUnsupportedRouterMode = errors.New("unsupported router mode")
)

const releaseVersion = "0.4.0"

type launcherConfig struct {
	modelMode      string
	modelEndpoint  string
	modelTimeout   time.Duration
	rpcPacketBytes int
	ollamaEndpoint string
	ollamaModel    string
	authHeader     string
	authValue      string

	backendMode string
	xsCommand   string
	sessionID   string
	branchID    string

	// New v0.3.0 fields
	dreamEnabled        bool
	dreamInactivityHrs  int
	dreamMinSessions    int
	dreamTopicDir       string
	maxTokensPerConsult int
	autoTerminateAudit  bool
	memoryIndexSize     int
	compactionTurns     int
	compactionRatio     float64

	// Local fast sidecar: "off" (default) or "needle"
	preprocessMode string
	needlePython   string
	needleBridge   string

	// Router settings. Execution bindings are local and separate from model schemas.
	routerTaskfile         string
	routerCommands         string
	hermesPaid             bool
	hermesDecision         string
	hermesMaxRequests      int
	preferences            router.Preferences
	routerMode             string
	routerTools            string
	routerDecisionEndpoint string
	routerCallerEndpoint   string
	routerJevBin           string
	routerJevProvider      string
	routerNeedleEngine     string
	routerNeedleWeights    string
	routerReplay           string
	routerMinProb          float64
	routerMinMargin        float64
	routerAllowWrite       bool
	routerAuthHeader       string
	routerAuthValue        string
}

type serveConfig struct {
	launcher launcherConfig
	bindAddr string
	port     int
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	if shouldShowVersion(args) {
		fmt.Fprintf(stdout, "pancakes-harness %s\n", releaseVersion)
		return 0
	}
	if shouldShowHelp(args) {
		if len(args) > 0 {
			switch strings.ToLower(strings.TrimSpace(args[0])) {
			case "serve":
				fmt.Fprint(stdout, serveUsage())
				return 0
			case "route":
				fmt.Fprint(stdout, routeUsage())
				return 0
			}
		}
		fmt.Fprint(stdout, mainUsage())
		return 0
	}
	if len(args) > 0 {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case "serve":
			return runServe(args[1:], stdout, stderr, getenv)
		case "route":
			return runRoute(args[1:], stdin, stdout, stderr, getenv)
		}
	}
	return runOneShot(args, stdin, stdout, stderr, getenv)
}

func runOneShot(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	cfg, prompt, err := parseConfig(args, stdin, getenv)
	if err != nil {
		fmt.Fprintf(stderr, "config error: %v\n", err)
		return 2
	}

	b, err := buildBackend(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "backend error: %v\n", err)
		return 2
	}

	adapter, err := buildAdapter(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "adapter error: %v\n", err)
		return 2
	}

	routerUnit, err := buildRouter(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "router error: %v\n", err)
		return 2
	}

	runner, err := buildRunner(cfg, routerUnit)
	if err != nil {
		fmt.Fprintf(stderr, "tool commands: %v\n", err)
		return 2
	}

	s, err := runtime.StartSession(runtime.Config{
		SessionID:       cfg.sessionID,
		DefaultBranchID: cfg.branchID,
		Backend:         b,
		ModelAdapter:    adapter,
		ToolRunner:      runner,
		ModelHeaders:    buildModelHeaders(cfg),
		Router:          routerUnit,
	})
	if err != nil {
		fmt.Fprintf(stderr, "start session: %v\n", err)
		return 1
	}

	ctx := context.Background()
	var cancel context.CancelFunc
	if cfg.modelTimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, cfg.modelTimeout)
		defer cancel()
	}

	out, err := s.HandleUserTurn(ctx, cfg.branchID, prompt)
	if err != nil {
		fmt.Fprintf(stderr, "turn failed: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "answer: %s\n", out.Answer)
	fmt.Fprintf(stdout, "envelope_bytes: %d\n", out.PacketEnvelopeBytes)
	fmt.Fprintf(stdout, "session: %s\n", out.SessionID)
	fmt.Fprintf(stdout, "branch: %s\n", out.BranchID)
	return 0
}

func runServe(args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	cfg, err := parseServeConfig(args, getenv)
	if err != nil {
		fmt.Fprintf(stderr, "config error: %v\n", err)
		return 2
	}

	b, err := buildBackend(cfg.launcher)
	if err != nil {
		fmt.Fprintf(stderr, "backend error: %v\n", err)
		return 2
	}
	adapter, err := buildAdapter(cfg.launcher)
	if err != nil {
		fmt.Fprintf(stderr, "adapter error: %v\n", err)
		return 2
	}

	// Initialize new v0.3.0 components
	memMgr := buildMemoryManager(cfg.launcher)
	dreamDaemon := buildDreamDaemon(cfg.launcher, memMgr, backendEventLog{b})
	auditCfg := buildAuditConfig(cfg.launcher)
	toolReg := tooling.NewRegistry()
	tooling.RegisterBuiltinTools(toolReg)

	// The fast sidecar lives as long as the server, not as long as a request.
	preprocessor, err := buildPreprocessor(cfg.launcher, backendEventLog{b})
	if err != nil {
		fmt.Fprintf(stderr, "preprocess error: %v\n", err)
		return 2
	}
	var sidecar runtime.Preprocessor
	if preprocessor != nil {
		preprocessor.Start(context.Background())
		defer preprocessor.Stop()
		sidecar = preprocessor
		fmt.Fprintf(stdout, "preprocess: %s sidecar (local)\n", cfg.launcher.preprocessMode)
	}

	routerUnit, err := buildRouter(cfg.launcher)
	if err != nil {
		fmt.Fprintf(stderr, "router error: %v\n", err)
		return 2
	}

	runner, err := buildRunner(cfg.launcher, routerUnit)
	if err != nil {
		fmt.Fprintf(stderr, "tool commands: %v\n", err)
		return 2
	}

	metricsReg := metrics.NewRegistry()

	api, err := server.New(server.Config{
		Backend:       b,
		ModelAdapter:  adapter,
		ToolRunner:    runner,
		ModelHeaders:  buildModelHeaders(cfg.launcher),
		Timeout:       cfg.launcher.modelTimeout,
		Metrics:       metricsReg,
		BackendMode:   cfg.launcher.backendMode,
		ModelMode:     cfg.launcher.modelMode,
		MemoryManager: memMgr,
		DreamDaemon:   dreamDaemon,
		AuditConfig:   auditCfg,
		ToolRegistry:  toolReg,
		Preprocessor:  sidecar,
		Router:        routerUnit,
	})
	if err != nil {
		fmt.Fprintf(stderr, "server init error: %v\n", err)
		return 1
	}

	addr := fmt.Sprintf("%s:%d", cfg.bindAddr, cfg.port)
	httpSrv := &http.Server{
		Addr:    addr,
		Handler: api.Handler(),
	}
	fmt.Fprintf(stdout, "serving on http://%s\n", addr)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(stderr, "serve failed: %v\n", err)
		return 1
	}
	return 0
}

func parseConfig(args []string, stdin io.Reader, getenv func(string) string) (launcherConfig, string, error) {
	cfg, err := parseLauncherFlags(args, getenv)
	if err != nil {
		return launcherConfig{}, "", err
	}
	prompt, err := readPrompt(cfg.remainingArgs, stdin)
	if err != nil {
		return launcherConfig{}, "", err
	}
	return cfg.launcher, prompt, nil
}

func parseServeConfig(args []string, getenv func(string) string) (serveConfig, error) {
	parsed, err := parseLauncherFlags(args, getenv)
	if err != nil {
		return serveConfig{}, err
	}
	if len(parsed.remainingArgs) > 0 {
		return serveConfig{}, errors.New("unexpected positional args for serve mode")
	}
	bind := strings.TrimSpace(parsed.bindAddr)
	if bind == "" {
		return serveConfig{}, errors.New("bind address is required")
	}
	if parsed.port <= 0 {
		return serveConfig{}, errors.New("port must be > 0")
	}

	return serveConfig{
		launcher: parsed.launcher,
		bindAddr: bind,
		port:     parsed.port,
	}, nil
}

type parsedFlags struct {
	launcher      launcherConfig
	bindAddr      string
	port          int
	remainingArgs []string
}

func parseLauncherFlags(args []string, getenv func(string) string) (parsedFlags, error) {
	return parseLauncherFlagsWithMode(args, getenv, false)
}

func parseLauncherFlagsWithMode(args []string, getenv func(string) string, routeOnly bool) (parsedFlags, error) {
	defaultTimeout, err := parseDurationOrDefault(getenv(envModelTimeout), 10*time.Second)
	if err != nil {
		return parsedFlags{}, err
	}

	modelModeDefault := stringOrDefault(getenv(envModelMode), "mock")
	modelEndpointDefault := strings.TrimSpace(getenv(envModelEndpoint))
	modelAuthHeaderDefault := stringOrDefault(getenv(envModelAuthHeader), "Authorization")
	modelAuthKeyDefault := strings.TrimSpace(getenv(envModelAuthKey))
	modelBearerDefault := strings.TrimSpace(getenv(envModelBearer))
	ollamaEndpointDefault := stringOrDefault(getenv(envOllamaEndpoint), "http://127.0.0.1:11434")
	ollamaModelDefault := strings.TrimSpace(getenv(envOllamaModel))
	backendModeDefault := stringOrDefault(getenv(envBackendMode), "memory")
	sessionIDDefault := stringOrDefault(getenv(envSessionID), "demo")
	branchIDDefault := stringOrDefault(getenv(envBranchID), "main")
	xsCommandDefault := stringOrDefault(getenv(envXSCommand), "xs")
	serveBindDefault := stringOrDefault(getenv(envServeBind), "127.0.0.1")
	servePortDefault, err := parseIntOrDefault(getenv(envServePort), 8080)
	if err != nil {
		return parsedFlags{}, err
	}

	// New v0.3.0 defaults
	dreamEnabledDefault := parseBoolOrDefault(getenv(envDreamEnabled), false)
	dreamInactivityHrsDefault, _ := parseIntOrDefault(getenv(envDreamInactivityHrs), 24)
	dreamMinSessionsDefault, _ := parseIntOrDefault(getenv(envDreamMinSessions), 5)
	dreamTopicDirDefault := strings.TrimSpace(getenv(envDreamTopicDir))
	maxTokensDefault, _ := parseIntOrDefault(getenv(envMaxTokensPerConsult), 16000)
	autoTerminateDefault := parseBoolOrDefault(getenv(envAutoTerminateAudit), false)
	memoryIndexDefault, _ := parseIntOrDefault(getenv(envMemoryIndexSize), 1024)
	compactionTurnsDefault, _ := parseIntOrDefault(getenv(envCompactionTurns), 10)
	compactionRatioDefault := parseFloatOrDefault(getenv(envCompactionRatio), 0.8)
	preprocessModeDefault := stringOrDefault(getenv(envPreprocessMode), "off")
	needlePythonDefault := strings.TrimSpace(getenv(envNeedlePython))
	needleBridgeDefault := strings.TrimSpace(getenv(envNeedleBridge))

	routerModeDefault := stringOrDefault(getenv(envRouterMode), "off")
	routerToolsDefault := strings.TrimSpace(getenv(envRouterTools))
	routerDecisionEndpointDefault := strings.TrimSpace(getenv(envRouterDecisionEndpoint))
	routerCallerEndpointDefault := strings.TrimSpace(getenv(envRouterCallerEndpoint))
	routerJevBinDefault := strings.TrimSpace(getenv(envRouterJevBin))
	routerJevProviderDefault := strings.TrimSpace(getenv(envRouterJevProvider))
	routerNeedleEngineDefault := strings.TrimSpace(getenv(envRouterNeedleEngine))
	routerNeedleWeightsDefault := strings.TrimSpace(getenv(envRouterNeedleWeights))
	routerReplayDefault := strings.TrimSpace(getenv(envRouterReplay))
	routerMinProbDefault := parseFloatOrDefault(getenv(envRouterMinProb), router.DefaultMinProbability)
	routerMinMarginDefault := parseFloatOrDefault(getenv(envRouterMinMargin), router.DefaultMinMargin)
	routerAllowWriteDefault := parseBoolOrDefault(getenv(envRouterAllowWrite), false)
	routerAuthHeaderDefault := stringOrDefault(getenv(envRouterAuthHeader), "Authorization")
	routerAuthKeyDefault := strings.TrimSpace(getenv(envRouterAuthKey))
	routerBearerDefault := strings.TrimSpace(getenv(envRouterBearer))

	fs := flag.NewFlagSet("harness", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	modelMode := modelModeDefault
	modelEndpoint := modelEndpointDefault
	modelAuthHeader := modelAuthHeaderDefault
	modelAuthKey := modelAuthKeyDefault
	modelBearer := modelBearerDefault
	ollamaEndpoint := ollamaEndpointDefault
	ollamaModel := ollamaModelDefault
	modelTimeout := defaultTimeout
	var rpcPacketBytes int
	backendMode := backendModeDefault
	xsCommand := xsCommandDefault
	sessionID := sessionIDDefault
	branchID := branchIDDefault
	serveBind := serveBindDefault
	servePort := servePortDefault

	// New v0.3.0 variables
	dreamEnabled := dreamEnabledDefault
	dreamInactivityHrs := dreamInactivityHrsDefault
	dreamMinSessions := dreamMinSessionsDefault
	dreamTopicDir := dreamTopicDirDefault
	maxTokensPerConsult := maxTokensDefault
	autoTerminateAudit := autoTerminateDefault
	memoryIndexSize := memoryIndexDefault
	compactionTurns := compactionTurnsDefault
	compactionRatio := compactionRatioDefault
	preprocessMode := preprocessModeDefault
	needlePython := needlePythonDefault
	needleBridge := needleBridgeDefault

	routerMode := routerModeDefault
	routerTools := routerToolsDefault
	routerTaskfile := strings.TrimSpace(getenv(envRouterTaskfile))
	routerCommands := strings.TrimSpace(getenv(envRouterCommands))
	hermesPaid := parseBoolOrDefault(getenv(envHermesPaid), false)
	hermesDecision := strings.TrimSpace(getenv(envHermesDecision))
	hermesMaxRequests, err := parseIntOrDefault(getenv(envHermesMaxRequests), router.DefaultMaxRequests)
	if err != nil {
		return parsedFlags{}, fmt.Errorf("%s must be a positive integer", envHermesMaxRequests)
	}
	routerDecisionEndpoint := routerDecisionEndpointDefault
	routerCallerEndpoint := routerCallerEndpointDefault
	routerJevBin := routerJevBinDefault
	routerJevProvider := routerJevProviderDefault
	routerNeedleEngine := routerNeedleEngineDefault
	routerNeedleWeights := routerNeedleWeightsDefault
	routerReplay := routerReplayDefault
	routerMinProb := routerMinProbDefault
	routerMinMargin := routerMinMarginDefault
	routerAllowWrite := routerAllowWriteDefault
	routerAuthHeader := routerAuthHeaderDefault
	routerAuthKey := routerAuthKeyDefault
	routerBearer := routerBearerDefault

	fs.StringVar(&modelMode, "model-mode", modelModeDefault, "model adapter mode: mock|http|ollama|rpc")
	fs.StringVar(&modelEndpoint, "model-endpoint", modelEndpointDefault, "HTTP model URL or absolute Unix socket path for rpc")
	fs.StringVar(&modelAuthHeader, "model-auth-header", modelAuthHeaderDefault, "HTTP auth header name")
	fs.StringVar(&modelAuthKey, "model-auth-key", modelAuthKeyDefault, "HTTP auth header value")
	fs.StringVar(&modelBearer, "model-bearer-token", modelBearerDefault, "HTTP bearer token (sent as Bearer token)")
	fs.IntVar(&rpcPacketBytes, "rpc-packet-bytes", model.DefaultRPCPacketBytes, "maximum JSON packet bytes for local RPC")
	fs.DurationVar(&modelTimeout, "model-timeout", defaultTimeout, "model call timeout (e.g. 10s)")
	fs.StringVar(&ollamaEndpoint, "ollama-endpoint", ollamaEndpointDefault, "Ollama API base URL")
	fs.StringVar(&ollamaModel, "ollama-model", ollamaModelDefault, "Ollama model name")
	fs.StringVar(&backendMode, "backend-mode", backendModeDefault, "backend mode: memory|xs")
	fs.StringVar(&xsCommand, "xs-command", xsCommandDefault, "xs command path when backend-mode=xs")
	fs.StringVar(&sessionID, "session-id", sessionIDDefault, "session id")
	fs.StringVar(&branchID, "branch-id", branchIDDefault, "branch id")
	fs.StringVar(&serveBind, "bind", serveBindDefault, "bind address (serve mode)")
	fs.IntVar(&servePort, "port", servePortDefault, "bind port (serve mode)")

	// New v0.3.0 flags (serve mode only)
	fs.BoolVar(&dreamEnabled, "dream-enabled", dreamEnabledDefault, "enable dream daemon background job")
	fs.IntVar(&dreamInactivityHrs, "dream-inactivity-hrs", dreamInactivityHrsDefault, "hours of inactivity before dreaming")
	fs.IntVar(&dreamMinSessions, "dream-min-sessions", dreamMinSessionsDefault, "min sessions before dreaming")
	fs.StringVar(&dreamTopicDir, "dream-topic-dir", dreamTopicDirDefault, "directory for topic memory files")
	fs.IntVar(&maxTokensPerConsult, "max-tokens-per-consult", maxTokensDefault, "max tokens per consult")
	fs.BoolVar(&autoTerminateAudit, "auto-terminate-audit", autoTerminateDefault, "auto-terminate when audit says complete")
	fs.IntVar(&memoryIndexSize, "memory-index-size", memoryIndexDefault, "max entries in RAM index")
	fs.IntVar(&compactionTurns, "compaction-turns", compactionTurnsDefault, "trigger compaction every N turns")
	fs.Float64Var(&compactionRatio, "compaction-ratio", compactionRatioDefault, "trigger compaction at this budget ratio")

	// Local fast sidecar (no API key)
	fs.StringVar(&preprocessMode, "preprocess", preprocessModeDefault, "fast ingress sidecar: off|needle")
	fs.StringVar(&needlePython, "needle-python", needlePythonDefault, "python interpreter for the needle bridge")
	fs.StringVar(&needleBridge, "needle-bridge", needleBridgeDefault, "path to scripts/needle_bridge.py")

	// v0.4.0 inference-independent router unit
	fs.StringVar(&routerTaskfile, "router-taskfile", routerTaskfile, "Go Task file exporting cactus: tools")
	fs.StringVar(&routerCommands, "router-commands", routerCommands, "local JSON tool command map for Hermes turns")
	fs.BoolVar(&hermesPaid, "hermes-allow-paid", hermesPaid, "enable metered Sail and HiAPI fallback")
	fs.StringVar(&hermesDecision, "hermes-decision", hermesDecision, "single read selection: local|jev|http")
	fs.IntVar(&hermesMaxRequests, "hermes-max-requests", hermesMaxRequests, "Hermes provider attempts per turn including retries")
	var preferences router.Preferences
	fs.Func("router-preferences", "load tagged style bullets from Markdown (repeatable)", preferences.Load)
	fs.StringVar(&routerMode, "router-mode", routerModeDefault, "router unit mode: off|local|jev|http|hermes")
	fs.StringVar(&routerTools, "router-tools", routerToolsDefault, "tool catalog JSON path for router unit")
	fs.StringVar(&routerDecisionEndpoint, "router-decision-endpoint", routerDecisionEndpointDefault, "HTTP decision model endpoint")
	fs.StringVar(&routerCallerEndpoint, "router-caller-endpoint", routerCallerEndpointDefault, "HTTP tool-call model endpoint")
	fs.StringVar(&routerJevBin, "router-jev-bin", routerJevBinDefault, "jev-decide binary path")
	fs.StringVar(&routerJevProvider, "router-jev-provider", routerJevProviderDefault, "jev-decide provider name")
	fs.StringVar(&routerNeedleEngine, "router-needle-engine", routerNeedleEngineDefault, "needle3 engine binary path")
	fs.StringVar(&routerNeedleWeights, "router-needle-weights", routerNeedleWeightsDefault, "needle3 weights file path")
	fs.StringVar(&routerReplay, "router-replay", routerReplayDefault, "recorded tool-call JSON fixture path")
	fs.Float64Var(&routerMinProb, "router-min-prob", routerMinProbDefault, "router minimum decision probability")
	fs.Float64Var(&routerMinMargin, "router-min-margin", routerMinMarginDefault, "router minimum decision margin")
	fs.BoolVar(&routerAllowWrite, "router-allow-write", routerAllowWriteDefault, "allow non-read-only tools in router")
	fs.StringVar(&routerAuthHeader, "router-auth-header", routerAuthHeaderDefault, "HTTP auth header name for router endpoints")
	fs.StringVar(&routerAuthKey, "router-auth-key", routerAuthKeyDefault, "HTTP auth header value for router endpoints")
	fs.StringVar(&routerBearer, "router-bearer-token", routerBearerDefault, "HTTP bearer token for router endpoints")

	if err := fs.Parse(args); err != nil {
		return parsedFlags{}, err
	}

	modelMode = strings.ToLower(strings.TrimSpace(modelMode))
	backendMode = strings.ToLower(strings.TrimSpace(backendMode))
	modelEndpoint = strings.TrimSpace(modelEndpoint)
	modelAuthHeader = strings.TrimSpace(modelAuthHeader)
	modelAuthKey = strings.TrimSpace(modelAuthKey)
	modelBearer = strings.TrimSpace(modelBearer)
	ollamaEndpoint = strings.TrimSpace(ollamaEndpoint)
	ollamaModel = strings.TrimSpace(ollamaModel)
	xsCommand = strings.TrimSpace(xsCommand)
	sessionID = strings.TrimSpace(sessionID)
	branchID = strings.TrimSpace(branchID)

	routerMode = strings.ToLower(strings.TrimSpace(routerMode))
	if routerMode == "" {
		routerMode = "off"
	}
	if routerMode != "off" && routerMode != "local" && routerMode != "jev" && routerMode != "http" && routerMode != "hermes" {
		return parsedFlags{}, fmt.Errorf("%w: %q", errUnsupportedRouterMode, routerMode)
	}
	if routerTaskfile != "" && (routerMode != "hermes" || routerCommands != "" || routerTools != "") {
		return parsedFlags{}, errors.New("router-taskfile requires router-mode=hermes and replaces router-tools and router-commands")
	}
	if routerMode == "hermes" && hermesDecision != "" && hermesDecision != "local" && hermesDecision != "jev" && hermesDecision != "http" {
		return parsedFlags{}, errors.New("hermes-decision must be local, jev or http")
	}
	if hermesMaxRequests < 1 {
		return parsedFlags{}, errors.New("hermes-max-requests must be positive")
	}
	if (routerMode == "http" || routerMode == "hermes" && hermesDecision == "http") && strings.TrimSpace(routerDecisionEndpoint) == "" {
		return parsedFlags{}, errors.New("router decision endpoint is required for HTTP decisions")
	}
	if routerMode == "hermes" && strings.TrimSpace(getenv(envModelTimeout)) == "" {
		// Leave enough time for several sequential decisions and failover.
		explicit := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "model-timeout" {
				explicit = true
			}
		})
		if !explicit {
			modelTimeout = 90 * time.Second
		}
	}
	routerAuthHeader = strings.TrimSpace(routerAuthHeader)
	routerAuthKey = strings.TrimSpace(routerAuthKey)
	routerBearer = strings.TrimSpace(routerBearer)
	if routerBearer != "" && routerAuthKey != "" {
		return parsedFlags{}, errConflictingAuth
	}
	routerAuthValue := routerAuthKey
	if routerBearer != "" {
		routerAuthValue = "Bearer " + routerBearer
	}

	if !routeOnly {
		if modelMode != "mock" && modelMode != "http" && modelMode != "ollama" && modelMode != "rpc" {
			return parsedFlags{}, fmt.Errorf("%w: %q", errUnsupportedModelMode, modelMode)
		}
		if backendMode != "memory" && backendMode != "xs" {
			return parsedFlags{}, fmt.Errorf("%w: %q", errUnsupportedBackend, backendMode)
		}
		preprocessMode = strings.ToLower(strings.TrimSpace(preprocessMode))
		if preprocessMode == "" {
			preprocessMode = "off"
		}
		if preprocessMode != "off" && preprocessMode != "needle" {
			return parsedFlags{}, fmt.Errorf("%w: %q", errUnsupportedPreprocess, preprocessMode)
		}
		if preprocessMode == "needle" && needleBridge == "" {
			return parsedFlags{}, fmt.Errorf("needle bridge is required when preprocess=%s (set %s)", preprocessMode, envNeedleBridge)
		}
		if modelMode == "http" && modelEndpoint == "" {
			return parsedFlags{}, errors.New("model endpoint is required in http mode")
		}
		if modelMode == "ollama" && ollamaModel == "" {
			return parsedFlags{}, errors.New("ollama model is required in ollama mode")
		}
		if modelBearer != "" && modelAuthKey != "" {
			return parsedFlags{}, errConflictingAuth
		}
	}

	authValue := modelAuthKey
	if modelBearer != "" {
		authValue = "Bearer " + modelBearer
	}

	return parsedFlags{
		launcher: launcherConfig{
			modelMode:              modelMode,
			modelEndpoint:          modelEndpoint,
			modelTimeout:           modelTimeout,
			rpcPacketBytes:         rpcPacketBytes,
			ollamaEndpoint:         ollamaEndpoint,
			ollamaModel:            ollamaModel,
			authHeader:             modelAuthHeader,
			authValue:              authValue,
			backendMode:            backendMode,
			xsCommand:              xsCommand,
			sessionID:              sessionID,
			branchID:               branchID,
			dreamEnabled:           dreamEnabled,
			dreamInactivityHrs:     dreamInactivityHrs,
			dreamMinSessions:       dreamMinSessions,
			dreamTopicDir:          dreamTopicDir,
			maxTokensPerConsult:    maxTokensPerConsult,
			autoTerminateAudit:     autoTerminateAudit,
			memoryIndexSize:        memoryIndexSize,
			compactionTurns:        compactionTurns,
			compactionRatio:        compactionRatio,
			preprocessMode:         preprocessMode,
			needlePython:           needlePython,
			needleBridge:           needleBridge,
			routerMode:             routerMode,
			routerTaskfile:         routerTaskfile,
			routerCommands:         routerCommands,
			hermesPaid:             hermesPaid,
			hermesDecision:         hermesDecision,
			hermesMaxRequests:      hermesMaxRequests,
			preferences:            preferences,
			routerTools:            strings.TrimSpace(routerTools),
			routerDecisionEndpoint: strings.TrimSpace(routerDecisionEndpoint),
			routerCallerEndpoint:   strings.TrimSpace(routerCallerEndpoint),
			routerJevBin:           strings.TrimSpace(routerJevBin),
			routerJevProvider:      strings.TrimSpace(routerJevProvider),
			routerNeedleEngine:     strings.TrimSpace(routerNeedleEngine),
			routerNeedleWeights:    strings.TrimSpace(routerNeedleWeights),
			routerReplay:           strings.TrimSpace(routerReplay),
			routerMinProb:          routerMinProb,
			routerMinMargin:        routerMinMargin,
			routerAllowWrite:       routerAllowWrite,
			routerAuthHeader:       routerAuthHeader,
			routerAuthValue:        routerAuthValue,
		},
		bindAddr:      strings.TrimSpace(serveBind),
		port:          servePort,
		remainingArgs: fs.Args(),
	}, nil
}

func readPrompt(args []string, stdin io.Reader) (string, error) {
	if len(args) > 0 {
		prompt := strings.TrimSpace(strings.Join(args, " "))
		if prompt != "" {
			return prompt, nil
		}
	}
	raw, err := io.ReadAll(stdin)
	if err != nil {
		return "", err
	}
	prompt := strings.TrimSpace(string(raw))
	if prompt == "" {
		return "", errEmptyPrompt
	}
	return prompt, nil
}

func buildBackend(cfg launcherConfig) (backend.Backend, error) {
	switch cfg.backendMode {
	case "memory":
		return backend.NewMemoryBackend(), nil
	case "xs":
		return xs.NewAdapter(xs.Config{Command: cfg.xsCommand}), nil
	default:
		return nil, fmt.Errorf("%w: %q", errUnsupportedBackend, cfg.backendMode)
	}
}

func buildAdapter(cfg launcherConfig) (model.Adapter, error) {
	switch cfg.modelMode {
	case "mock":
		return model.MockAdapter{
			NameValue: "demo-mock",
			CallFunc: func(ctx context.Context, req model.Request) ([]byte, error) {
				return []byte(`{"decision":"answer","answer":"demo response"}`), nil
			},
		}, nil
	case "rpc":
		return model.NewRPCAdapter(cfg.modelEndpoint, cfg.rpcPacketBytes, cfg.modelTimeout)
	case "http":
		return model.NewHTTPAdapter(model.HTTPConfig{
			Endpoint:     cfg.modelEndpoint,
			APIKey:       cfg.authValue,
			APIKeyHeader: cfg.authHeader,
			Timeout:      cfg.modelTimeout,
		}), nil
	case "ollama":
		return model.NewOllamaAdapter(model.OllamaConfig{
			Endpoint: cfg.ollamaEndpoint,
			Model:    cfg.ollamaModel,
			Timeout:  cfg.modelTimeout,
		}), nil
	default:
		return nil, fmt.Errorf("%w: %q", errUnsupportedModelMode, cfg.modelMode)
	}
}

func buildModelHeaders(cfg launcherConfig) []assembler.Header {
	headers := []assembler.Header{
		{Name: "Content-Type", Value: "application/json"},
	}
	if cfg.authValue != "" {
		headers = append(headers, assembler.Header{Name: cfg.authHeader, Value: cfg.authValue})
	}
	return headers
}

func stringOrDefault(v, d string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return d
	}
	return v
}

func parseDurationOrDefault(raw string, d time.Duration) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return d, nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s=%q: %w", envModelTimeout, raw, err)
	}
	return parsed, nil
}

func parseIntOrDefault(raw string, d int) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return d, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid %s=%q", envServePort, raw)
	}
	return n, nil
}

func parseFloatOrDefault(raw string, d float64) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return d
	}
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return d
	}
	return n
}

func parseBoolOrDefault(raw string, d bool) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return d
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return d
	}
	return v
}

// --- v0.3.0 component builders ---

func buildMemoryManager(cfg launcherConfig) *memory.Manager {
	indexSize := cfg.memoryIndexSize
	if indexSize <= 0 {
		indexSize = 1024
	}
	return memory.NewManager(memory.Config{
		TopicDir:        cfg.dreamTopicDir,
		MaxIndexEntries: indexSize,
	})
}

func buildDreamDaemon(cfg launcherConfig, memMgr *memory.Manager, eventLog dream.EventLog) *dream.Daemon {
	if !cfg.dreamEnabled {
		return nil
	}
	return dream.NewDaemon(dream.Config{
		Enabled:         cfg.dreamEnabled,
		InactivityHours: cfg.dreamInactivityHrs,
		MinSessions:     cfg.dreamMinSessions,
		TopicDir:        cfg.dreamTopicDir,
	}, memMgr, eventLog)
}

// backendEventLog adapts backend.Backend to dream.EventLog
type backendEventLog struct {
	b backend.Backend
}

func (w backendEventLog) ListBySession(ctx context.Context, sessionID string) ([]eventlog.Event, error) {
	return w.b.ListEventsBySession(ctx, sessionID)
}

func (w backendEventLog) AppendEvent(ctx context.Context, e eventlog.Event) error {
	return w.b.AppendEvent(ctx, e)
}

// buildPreprocessor starts the fast ingress sidecar, or returns nil when it is
// switched off. A nil *Daemon is never handed to the server: the caller wraps
// it so an off switch cannot become a nil-interface panic.
func buildPreprocessor(cfg launcherConfig, eventLog preprocess.EventLog) (*preprocess.Daemon, error) {
	switch cfg.preprocessMode {
	case "", "off":
		return nil, nil
	case "needle":
		adapter, err := preprocess.NewNeedleAdapter(preprocess.NeedleConfig{
			Python:  cfg.needlePython,
			Bridge:  cfg.needleBridge,
			Timeout: preprocess.DefaultNeedleTimeout,
		})
		if err != nil {
			return nil, err
		}
		return preprocess.NewDaemon(preprocess.Config{
			FastAdapter: adapter,
			EventLog:    eventLog,
			Timeout:     preprocess.DefaultNeedleTimeout,
			MaxWorkers:  1,
			QueueSize:   32,
		})
	default:
		return nil, fmt.Errorf("%w: %q", errUnsupportedPreprocess, cfg.preprocessMode)
	}
}

func buildAuditConfig(cfg launcherConfig) audit.Config {
	maxTokens := cfg.maxTokensPerConsult
	if maxTokens <= 0 {
		maxTokens = 16000
	}
	return audit.Config{
		MaxTokensPerConsult:          maxTokens,
		AutoTerminateOnAuditComplete: cfg.autoTerminateAudit,
	}
}

// Commands are an explicit local opt-in. Catalog descriptions and model
// replies cannot name executables or supply argv.
func buildRunner(cfg launcherConfig, r *router.Router) (*tools.Runner, error) {
	if cfg.routerCommands == "" && cfg.routerTaskfile == "" {
		return tools.NewRunner(nil), nil
	}
	if !r.Planning() || r.Status().ToolCaller == "" {
		return nil, errors.New("tool execution requires Hermes and a configured tool caller")
	}
	if cfg.routerTaskfile != "" {
		commands := make(map[string]tools.CommandSpec)
		for _, name := range r.ToolNames() {
			commands[name] = tools.CommandSpec{Path: "task", Args: []string{"--silent", "--taskfile", cfg.routerTaskfile, taskPrefix + name}}
		}
		return tools.NewRunner(commands), nil
	}
	raw, err := os.ReadFile(cfg.routerCommands)
	if err != nil {
		return nil, err
	}
	var commands map[string]tools.CommandSpec
	if err := json.Unmarshal(raw, &commands); err != nil {
		return nil, err
	}
	for name, command := range commands {
		if !r.HasTool(name) || strings.TrimSpace(command.Path) == "" {
			return nil, fmt.Errorf("unknown tool or empty path for %q", name)
		}
	}
	return tools.NewRunner(commands), nil
}

func buildRouter(cfg launcherConfig) (*router.Router, error) {
	if cfg.routerMode == "" || cfg.routerMode == "off" {
		return nil, nil
	}
	var catalog router.Catalog
	var err error
	if cfg.routerTaskfile != "" {
		catalog, err = taskCatalog(cfg.routerTaskfile)
	} else if cfg.routerTools != "" {
		catalog, err = router.LoadCatalog(cfg.routerTools)
	}
	if err != nil {
		return nil, err
	}

	var caller router.ToolCaller
	switch {
	case cfg.routerReplay != "":
		caller = router.ReplayToolCaller{Path: cfg.routerReplay}
	case cfg.routerCallerEndpoint != "":
		caller = router.HTTPToolCaller{
			Endpoint:     cfg.routerCallerEndpoint,
			APIKey:       cfg.routerAuthValue,
			APIKeyHeader: cfg.routerAuthHeader,
			Timeout:      cfg.modelTimeout,
		}
	case cfg.routerNeedleEngine != "" && cfg.routerNeedleWeights != "":
		caller = router.NeedleToolCaller{
			Engine:  cfg.routerNeedleEngine,
			Weights: cfg.routerNeedleWeights,
		}
	}

	var planner *hermes.Client
	var decision router.DecisionModel
	decisionMode := cfg.routerMode
	if cfg.routerMode == "hermes" {
		planner = hermes.New(cfg.hermesPaid)
		decisionMode = cfg.hermesDecision
	}
	switch decisionMode {
	case "", "local":
		if planner == nil {
			decision = router.RuleDecisionModel{}
		}
	case "jev":
		bin := cfg.routerJevBin
		if bin == "" {
			bin, _ = exec.LookPath("jev-decide")
		}
		decision = router.JevDecisionModel{
			Bin:      bin,
			Provider: cfg.routerJevProvider,
		}
	case "http":
		decision = router.HTTPDecisionModel{
			Endpoint:     cfg.routerDecisionEndpoint,
			APIKey:       cfg.routerAuthValue,
			APIKeyHeader: cfg.routerAuthHeader,
			Timeout:      cfg.modelTimeout,
		}
	default:
		return nil, fmt.Errorf("%w: %q", errUnsupportedRouterMode, cfg.routerMode)
	}

	return router.New(router.Config{
		Catalog:       catalog,
		ToolCaller:    caller,
		DecisionModel: decision,
		Planner:       planner,
		MaxRequests:   cfg.hermesMaxRequests,
		Preferences:   cfg.preferences,
		Policy: router.Policy{
			MinProbability: cfg.routerMinProb,
			MinMargin:      cfg.routerMinMargin,
			AllowWrite:     cfg.routerAllowWrite,
		},
	}), nil
}

// runRoute executes the router unit directly without constructing any backend
// or inference model adapter.
func runRoute(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	parsed, err := parseLauncherFlagsWithMode(args, getenv, true)
	if err != nil {
		fmt.Fprintf(stderr, "config error: %v\n", err)
		return 2
	}
	if parsed.launcher.routerMode == "" || parsed.launcher.routerMode == "off" {
		parsed.launcher.routerMode = "local"
	}
	prompt, err := readPrompt(parsed.remainingArgs, stdin)
	if err != nil {
		fmt.Fprintf(stderr, "config error: %v\n", err)
		return 2
	}
	r, err := buildRouter(parsed.launcher)
	if err != nil {
		fmt.Fprintf(stderr, "router error: %v\n", err)
		return 2
	}
	ctx := context.Background()
	var cancel context.CancelFunc
	if parsed.launcher.modelTimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, parsed.launcher.modelTimeout)
		defer cancel()
	}
	decision, err := r.Route(ctx, router.RouteInput{Question: prompt})
	if err != nil {
		fmt.Fprintf(stderr, "route failed: %v\n", err)
		return 1
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(decision)
	return 0
}

func shouldShowHelp(args []string) bool {
	for _, arg := range args {
		switch strings.TrimSpace(arg) {
		case "-h", "--help", "help":
			return true
		}
	}
	return false
}

func shouldShowVersion(args []string) bool {
	for _, arg := range args {
		switch strings.TrimSpace(arg) {
		case "-version", "--version", "version":
			return true
		}
	}
	return false
}

func mainUsage() string {
	return `pancakes-harness ` + releaseVersion + `

Local-first context, routing, and egress kernel.
It reconstructs local consult context, routes requests through an inference-independent router unit (decision + tool-call models), shapes a bounded model-facing artifact, preserves replayable branch state, and exposes a thin ingress API.
It is intentionally not the full agent execution/control plane.

Usage:
  harness [flags] <prompt>
  harness [flags] < <prompt-file>
  harness serve [flags]
  harness route [flags] <question>

One-shot flags:
  -model-mode string
        model adapter mode: mock|http|ollama|rpc
  -model-endpoint string
        HTTP model URL or absolute Unix socket path for rpc
  -rpc-packet-bytes int
        maximum JSON packet bytes for local RPC (default 65536)
  -model-auth-header string
        HTTP auth header name
  -model-auth-key string
        HTTP auth header value
  -model-bearer-token string
        HTTP bearer token (sent as Bearer token)
  -model-timeout duration
        model call timeout (e.g. 10s)
  -ollama-endpoint string
        Ollama API base URL
  -ollama-model string
        Ollama model name
  -backend-mode string
        backend mode: memory|xs
  -xs-command string
        xs command path when backend-mode=xs
  -session-id string
        session id
  -branch-id string
        branch id
  -router-commands string
        local JSON tool command map for Hermes turns
  -router-mode string
        router mode: off|local|jev|http|hermes
  -hermes-allow-paid
        enable metered Sail and HiAPI fallback
  -hermes-decision string
        single read selection: local (explicit /tool only), jev or http
  -hermes-max-requests int
        maximum Hermes attempts including retries (default 4)
  -router-preferences string
        Markdown file with tagged style rules (repeatable)
  -router-taskfile string
        Go Task file exporting cactus: tools (Hermes)
  -router-tools string
        tool catalog JSON path for the router unit

Serve flags:
  -bind string
        bind address (serve mode)
  -port int
        bind port (serve mode)

Examples:
  harness -model-mode mock "hello harness"
  harness route -router-mode local -router-tools tools.example.json "what is this machine's hostname"
  harness serve -model-mode ollama -ollama-model qwen3:0.6b
  harness -version
`
}

func serveUsage() string {
	return `pancakes-harness ` + releaseVersion + `

Usage:
  harness serve [flags]

Flags:
  -model-mode string
        model adapter mode: mock|http|ollama|rpc
  -model-endpoint string
        HTTP model URL or absolute Unix socket path for rpc
  -rpc-packet-bytes int
        maximum JSON packet bytes for local RPC (default 65536)
  -model-auth-header string
        HTTP auth header name
  -model-auth-key string
        HTTP auth header value
  -model-bearer-token string
        HTTP bearer token (sent as Bearer token)
  -model-timeout duration
        model call timeout (e.g. 10s)
  -ollama-endpoint string
        Ollama API base URL
  -ollama-model string
        Ollama model name
  -backend-mode string
        backend mode: memory|xs
  -xs-command string
        xs command path when backend-mode=xs
  -session-id string
        default session id for one-shot parity
  -branch-id string
        default branch id for one-shot parity
  -bind string
        bind address (serve mode)
  -port int
        bind port (serve mode)
  -preprocess string
        fast ingress sidecar: off|needle (local, no API key)
  -needle-python string
        python interpreter for the needle bridge
  -needle-bridge string
        path to scripts/needle_bridge.py
  -router-commands string
        local JSON tool command map for Hermes turns
  -router-mode string
        router unit: off|local|jev|http|hermes
  -hermes-allow-paid
        enable metered Sail and HiAPI fallback
  -hermes-decision string
        single read selection: local (explicit /tool only), jev or http
  -hermes-max-requests int
        maximum Hermes attempts including retries (default 4)
  -router-preferences string
        Markdown file with tagged style rules (repeatable)
  -router-taskfile string
        Go Task file exporting cactus: tools (Hermes)
  -router-tools string
        tool catalog JSON path for router unit
  -router-decision-endpoint string
        HTTP decision model endpoint (when router-mode=http)
  -router-caller-endpoint string
        HTTP tool-call model endpoint
  -router-jev-bin string
        jev-decide binary path (when router-mode=jev)
  -router-jev-provider string
        jev-decide provider name
  -router-replay string
        recorded tool-call JSON fixture path

Example:
  harness serve -model-mode ollama -ollama-model qwen3:0.6b -bind 127.0.0.1 -port 8080
  harness serve -model-mode mock -router-mode local -router-tools tools.example.json
`
}

func routeUsage() string {
	return `pancakes-harness ` + releaseVersion + `

Usage:
  harness route [flags] <question>

Runs the inference-independent router unit (decision model + tool-call model)
and prints the RouteDecision JSON without invoking any inference adapter.

Flags:
  -router-mode string
        decision backend: local|jev|http|hermes (default local)
  -hermes-allow-paid
        enable metered Sail and HiAPI fallback
  -hermes-decision string
        single read selection: local (explicit /tool only), jev or http
  -hermes-max-requests int
        maximum Hermes attempts including retries (default 4)
  -router-taskfile string
        Go Task file exporting cactus: tools (Hermes)
  -router-tools string
        tool catalog JSON path
  -router-decision-endpoint string
        HTTP decision model endpoint
  -router-caller-endpoint string
        HTTP tool-call model endpoint
  -router-jev-bin string
        jev-decide binary path
  -router-jev-provider string
        jev-decide provider name
  -router-needle-engine string
        needle3 engine binary path
  -router-needle-weights string
        needle3 weights file path
  -router-replay string
        recorded tool-call JSON fixture path
  -router-min-prob float
        minimum decision probability (default 0.8)
  -router-min-margin float
        minimum decision margin (default 0.15)
  -router-allow-write
        allow non-read-only tools
`
}
