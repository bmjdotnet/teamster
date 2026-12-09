// Command wms-mcp is an MCP stdio server exposing work management operations
// to agents. It reads JSON-RPC 2.0 requests from stdin and writes responses to
// stdout, backed by MySQL.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/bmjdotnet/teamster/internal/config"
	"github.com/bmjdotnet/teamster/internal/logging"
	mcpwms "github.com/bmjdotnet/teamster/internal/mcp/wms"
	"github.com/bmjdotnet/teamster/internal/redact"
	"github.com/bmjdotnet/teamster/internal/store"
	_ "github.com/bmjdotnet/teamster/internal/store/mysql" // registers mysql, mariadb
	"github.com/bmjdotnet/teamster/internal/version"
	"github.com/bmjdotnet/teamster/internal/wms"
)

// rpcRequest is the minimal JSON-RPC 2.0 request shape we need to parse.
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      interface{}     `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func respond(id interface{}, result interface{}) {
	out, _ := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
	fmt.Println(string(out))
}

func respondError(id interface{}, code int, message string) {
	out, _ := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]interface{}{"code": code, "message": message},
	})
	fmt.Println(string(out))
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version", "-v":
			fmt.Printf("wms-mcp %s\n", version.String())
			os.Exit(0)
		}
	}

	cfg, err := config.Load()
	if err != nil {
		slog.Error("config load failed", "component", "wms-mcp", "error", err)
		os.Exit(1)
	}

	logger := logging.Init("wms-mcp")

	s, err := store.Open(context.Background(), cfg.StoreDSN.Raw,
		store.WithRequireTagsOnDone(cfg.RequireTagsOnDone))
	if err != nil {
		logger.Error("opening store failed", "dsn", redact.Redact(cfg.StoreDSN.Raw), "error", err)
		os.Exit(1)
	}
	defer s.Close() //nolint:errcheck
	var wmsStore wms.Store = s

	// Reconcile the declared tag vocabulary (teamster.yaml `tags:`) into the
	// seed vocabulary before serving. Non-fatal: a bad vocab line must not stop
	// the MCP — log the error and proceed with whatever seeds the migrations
	// already established (honor no-silent-failures: log, don't swallow).
	if specs := cfg.TagSpecs(); len(specs) > 0 {
		if err := wmsStore.ReconcileVocabulary(context.Background(), specs); err != nil {
			logger.Error("reconciling tag vocabulary failed", "tag_keys", len(specs), "error", err)
		} else {
			logger.Info("reconciled tag vocabulary", "tag_keys", len(specs))
		}
	}

	eng := wms.NewEngine(wmsStore, nil)

	eng.AddObserver(wms.NewJournalObserver(wmsStore))

	if hookURL := os.Getenv("TEAMSTER_HOOK_SERVER_URL"); hookURL != "" {
		eng.AddObserver(wms.NewHookObserver(hookURL, cfg.Host))
	}

	sr := wms.NewJSONLSignalReader()
	classifier := wms.NewRuleClassifier(wmsStore, sr, cfg.LogFile)
	mcpwms.ActiveClassifier = classifier
	mcpwms.CreatorUser = cfg.User
	eng.AddObserver(wms.NewClassifierObserver(classifier))

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}

		if req.ID == nil {
			continue
		}

		switch req.Method {
		case "initialize":
			// Capture the connection's clientInfo.name (e.g. "claude-code",
			// "codex-mcp-client") as process-level state: wms-mcp is a
			// per-connection stdio process, so one process = one connection.
			// Used by mcpwms.HandleToolCall to decide whether the
			// ~/.claude/current-session-id fallback is safe for this
			// connection (see mcpwms.ConnectionClientName). Absent or
			// unparseable params leave it at its zero value "", which is
			// itself a valid (fallback-eligible, legacy) state.
			var initParams struct {
				ClientInfo struct {
					Name string `json:"name"`
				} `json:"clientInfo"`
			}
			if err := json.Unmarshal(req.Params, &initParams); err == nil {
				mcpwms.ConnectionClientName = initParams.ClientInfo.Name
			}
			respond(req.ID, map[string]interface{}{
				"protocolVersion": "2024-11-05",
				"serverInfo":      map[string]interface{}{"name": "wms-mcp", "version": version.Version},
				"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}},
			})

		case "tools/list":
			respond(req.ID, map[string]interface{}{"tools": mcpwms.ToolDefs})

		case "tools/call":
			if callErr := mcpwms.CheckStdioIdentity(req.Params); callErr != nil {
				respondError(req.ID, callErr.Code, callErr.Message)
				continue
			}
			result, callErr := mcpwms.HandleToolCall(wmsStore, eng, req.Params)
			if callErr != nil {
				respondError(req.ID, callErr.Code, callErr.Message)
			} else {
				respond(req.ID, result)
			}

		default:
			respondError(req.ID, -32601, "method not found: "+req.Method)
		}
	}
}
