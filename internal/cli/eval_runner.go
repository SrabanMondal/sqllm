package cli

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/SrabanMondal/text2sql/internal/config"
	"github.com/SrabanMondal/text2sql/internal/db"
	"github.com/SrabanMondal/text2sql/internal/llm"
	runtimecfg "github.com/SrabanMondal/text2sql/internal/runtime"
)

// EvalRunnerInput captures all dependencies for running an eval pass.
type EvalRunnerInput struct {
	BaseRuntime *runtimecfg.Runtime
	Dataset     *EvalDataset
	EvalDBPath  string
	Log         *slog.Logger
}

// EvalCaseResult stores per-query eval output for MVP reporting.
type EvalCaseResult struct {
	Mode             AskPipelineMode
	ID               string
	Question         string
	FinalSQL         string
	ExecutionSuccess bool
	Error            string
	EXEvaluated      bool
	EXCorrect        bool
	EXError          string
	RequiredTables   []string
	RetrievedTables  []string
	Precision        float64
	Recall           float64
	HasRetrievalGT   bool
	LatencyMs        int64
	IterationCount   int
	ToolCalls        []string
	MaxFullTables    int
	MaxPartialTables int
}

// EvalSummary stores aggregate metrics for MVP.
type EvalSummary struct {
	TotalQueries          int
	ExecutionSuccessCount int
	ExecutionSuccessRate  float64
	EXCount               int
	EXRate                float64
	EXEvaluatedCount      int
	RetrievalEvaluated    int
	AveragePrecision      float64
	AverageRecall         float64
	AverageLatencyMs      float64
	AverageIterationCount float64
}

// EvalModeResult contains all case-level and summary metrics for one mode.
type EvalModeResult struct {
	Mode    AskPipelineMode
	Cases   []EvalCaseResult
	Summary EvalSummary
}

// EvalRunResult wraps per-mode evaluation results.
type EvalRunResult struct {
	Modes []EvalModeResult
}

var defaultEvalModes = []AskPipelineMode{
	AskModeFullAgent,
	AskModeSingleShot,
	AskModeNoAgent,
}

var evalTableIntents = map[string]string{
	"users":             "Stores customer account profiles, loyalty tiers, referral links, and account activity status.",
	"addresses":         "Stores user billing and shipping addresses; links each address to a user account.",
	"suppliers":         "Stores supplier companies that provide products, including contact details, region, and supplier quality indicators.",
	"categories":        "Stores product taxonomy with parent-child hierarchy used to group products by business category.",
	"products":          "Stores sellable catalog items with SKU, category assignment, pricing baseline, lifecycle, and physical attributes.",
	"product_suppliers": "Links products to suppliers and captures sourcing details such as supplier SKU, cost price, lead time, and primary source flag.",
	"inventory":         "Stores per-product warehouse stock levels, reserved units, reorder thresholds, and expected restock dates.",
	"orders":            "Stores customer order headers including user, status timeline, shipping address, and financial totals.",
	"order_items":       "Stores line items within orders, linking each order to purchased products with quantity, pricing, discounts, and return events.",
	"payments":          "Stores payment attempts and outcomes for orders, including method, amount, status, settlement time, and transaction reference.",
	"shipments":         "Stores shipment execution for orders, including carrier, tracking, ship/delivery timestamps, shipping cost, and delivery exceptions.",
	"reviews":           "Stores customer product reviews with ratings, content, helpfulness, moderation flags, and optional link to the purchasing order.",
	"coupons":           "Stores promotional coupon definitions, discount rules, validity windows, and redemption constraints.",
	"order_coupons":     "Links orders to applied coupons and records discount amounts applied at checkout.",
}

var evalColumnSemanticHints = map[string]map[string]string{
	"users": {
		"loyalty_tier":        "customer loyalty tier text. exact values: 'bronze', 'silver', 'gold', 'platinum'.",
		"is_active":           "binary account status flag. exact values: 1 (active), 0 (inactive).",
		"referred_by_user_id": "self-reference to referring user id; NULL means no referral.",
	},
	"addresses": {
		"address_type": "address role text. exact values: 'shipping', 'billing'.",
		"state":        "state/region code. exact values: 'WA', 'TX', 'IL', 'CA', 'CO', 'FL', 'ON', 'LDN'.",
		"country":      "country name text. exact values: 'USA', 'Canada', 'UK'.",
		"is_default":   "binary default-address flag. exact values: 1 (default), 0 (non-default).",
	},
	"suppliers": {
		"country":   "supplier country text. exact values: 'USA', 'Canada', 'Germany', 'India', 'Japan'.",
		"is_active": "binary supplier active flag. exact values: 1 (active), 0 (inactive).",
	},
	"categories": {
		"is_active": "binary category active flag. exact values: 1 (active), 0 (inactive).",
	},
	"products": {
		"sku": "internal stock keeping unit identifier for products.",
	},
	"product_suppliers": {
		"supplier_sku": "supplier-specific product identifier used by supplier catalog.",
		"is_primary":   "binary preferred-supplier flag for product sourcing. exact values: 1 (primary), 0 (secondary).",
	},
	"inventory": {
		"warehouse_code": "warehouse identifier text in pattern 'WH-<number>'.",
	},
	"orders": {
		"status": "order lifecycle status text. exact values: 'pending_payment', 'processing', 'shipped', 'delivered', 'completed', 'returned', 'cancelled'.",
		"notes":  "optional internal order note free text; common values include 'Gift order' and 'Address verification needed'.",
	},
	"payments": {
		"payment_method": "payment method text. exact values: 'card', 'wallet', 'bank_transfer', 'cod'.",
		"payment_status": "payment state text. exact values: 'pending', 'paid', 'failed'.",
	},
	"shipments": {
		"carrier":            "shipping carrier name text. exact values: 'DHL', 'UPS', 'FedEx', 'USPS'.",
		"delivery_exception": "shipment exception reason text. exact values: 'lost_in_transit', 'address_not_found'; NULL means no exception.",
	},
	"reviews": {
		"rating": "integer customer rating from 1 to 5 inclusive.",
	},
	"coupons": {
		"discount_type": "coupon discount type text. exact values: 'percent', 'fixed'.",
	},
}

func RunEvaluation(input EvalRunnerInput) (*EvalRunResult, error) {
	if input.BaseRuntime == nil {
		return nil, fmt.Errorf("base runtime is required")
	}
	if input.Dataset == nil {
		return nil, fmt.Errorf("dataset is required")
	}
	if strings.TrimSpace(input.EvalDBPath) == "" {
		return nil, fmt.Errorf("eval db path is required")
	}

	log := input.Log
	if log == nil {
		log = slog.Default()
	}

	if err := setupEvalSQLiteDB(input.EvalDBPath); err != nil {
		return nil, err
	}

	evalRuntime, err := buildEvalRuntime(input.BaseRuntime, input.EvalDBPath)
	if err != nil {
		return nil, err
	}

	store, storeCleanup, err := prepareEvalMetadataStore(evalRuntime, log)
	if err != nil {
		return nil, err
	}
	defer storeCleanup()

	askClient, repairClient, err := buildEvalLLMClients(evalRuntime, log)
	if err != nil {
		return nil, err
	}

	if err := injectEvalIntentsAndEmbeddings(store, askClient, evalRuntime.Models.Embedding, log); err != nil {
		return nil, err
	}

	evalDB, err := sql.Open("sqlite3", input.EvalDBPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open eval database for scoring: %w", err)
	}
	defer evalDB.Close()

	modeResults := make([]EvalModeResult, 0, len(defaultEvalModes))
	for _, mode := range defaultEvalModes {
		modeResult, err := runEvaluationMode(mode, input.Dataset, evalRuntime, store, askClient, repairClient, evalDB, log)
		if err != nil {
			return nil, err
		}
		modeResults = append(modeResults, *modeResult)
	}

	return &EvalRunResult{Modes: modeResults}, nil
}

func runEvaluationMode(
	mode AskPipelineMode,
	dataset *EvalDataset,
	evalRuntime *runtimecfg.Runtime,
	store db.Store,
	askClient llm.Client,
	repairClient llm.Client,
	evalDB *sql.DB,
	log *slog.Logger,
) (*EvalModeResult, error) {
	caseResults := make([]EvalCaseResult, 0, len(dataset.Cases))
	totalLatency := int64(0)
	totalIterations := 0
	successCount := 0
	exCount := 0
	exEvaluated := 0
	retrievalEvaluated := 0
	precisionSum := 0.0
	recallSum := 0.0

	for _, c := range dataset.Cases {
		separator := strings.Repeat("-", 96)
		log.Info(separator)
		log.Info("eval query start", "mode", mode, "id", c.ID, "question", c.Question)
		if expected := strings.TrimSpace(c.ExpectedSQL); expected != "" {
			log.Info("eval expected SQL", "mode", mode, "id", c.ID, "sql", expected)
		}

		trace := &AskPipelineTrace{}
		startedAt := time.Now()

		result, runErr := RunAskPipeline(AskPipelineInput{
			Query:           c.Question,
			Runtime:         evalRuntime,
			Store:           store,
			AskClient:       askClient,
			RepairClient:    repairClient,
			EnableExecution: true,
			Trace:           trace,
			Log:             log,
			Mode:            mode,
		})

		latencyMs := trace.TotalLatencyMs
		if latencyMs == 0 {
			latencyMs = time.Since(startedAt).Milliseconds()
		}

		iterCount := len(trace.Iterations)
		if result != nil && result.IterationCount > 0 {
			iterCount = result.IterationCount
		}

		toolCalls, maxFull, maxPartial := summarizeTrace(trace)

		caseResult := EvalCaseResult{
			Mode:             mode,
			ID:               c.ID,
			Question:         c.Question,
			LatencyMs:        latencyMs,
			IterationCount:   iterCount,
			ToolCalls:        toolCalls,
			MaxFullTables:    maxFull,
			MaxPartialTables: maxPartial,
			RequiredTables:   normalizeTableSet(c.RequiredTables),
		}

		if result != nil {
			caseResult.FinalSQL = result.FinalSQL
			caseResult.RetrievedTables = normalizeTableSet(result.RetrievedTables)
		}

		if mode != AskModeNoAgent && len(caseResult.RequiredTables) > 0 {
			caseResult.HasRetrievalGT = true
			caseResult.Precision, caseResult.Recall = computePrecisionRecall(caseResult.RetrievedTables, caseResult.RequiredTables)
			retrievalEvaluated++
			precisionSum += caseResult.Precision
			recallSum += caseResult.Recall
		}

		switch {
		case runErr != nil:
			caseResult.ExecutionSuccess = false
			caseResult.Error = runErr.Error()
		case result != nil && result.ExecutionErr != nil:
			caseResult.ExecutionSuccess = false
			caseResult.Error = result.ExecutionErr.Error()
		default:
			caseResult.ExecutionSuccess = true
			successCount++
		}

		expectedSQL := strings.TrimSpace(c.ExpectedSQL)
		if expectedSQL != "" {
			caseResult.EXEvaluated = true
			exEvaluated++

			if result == nil || strings.TrimSpace(caseResult.FinalSQL) == "" {
				caseResult.EXCorrect = false
				if runErr != nil {
					caseResult.EXError = runErr.Error()
				} else {
					caseResult.EXError = "missing generated SQL"
				}
			} else {
				expectedHash, expectedErr := executeAndHashQuery(evalDB, expectedSQL)
				generatedHash, generatedErr := executeAndHashQuery(evalDB, caseResult.FinalSQL)

				if expectedErr != nil {
					caseResult.EXCorrect = false
					caseResult.EXError = fmt.Sprintf("expected SQL execution failed: %v", expectedErr)
				} else if generatedErr != nil {
					caseResult.EXCorrect = false
					caseResult.EXError = fmt.Sprintf("generated SQL execution failed: %v", generatedErr)
				} else {
					caseResult.EXCorrect = expectedHash == generatedHash
					if !caseResult.EXCorrect {
						caseResult.EXError = "result hash mismatch"
					}
				}
			}

			if caseResult.EXCorrect {
				exCount++
			}
		}

		caseResults = append(caseResults, caseResult)
		totalLatency += latencyMs
		totalIterations += iterCount
	}

	total := len(caseResults)
	summary := EvalSummary{
		TotalQueries:          total,
		ExecutionSuccessCount: successCount,
		EXCount:               exCount,
		EXEvaluatedCount:      exEvaluated,
		RetrievalEvaluated:    retrievalEvaluated,
	}
	if total > 0 {
		summary.ExecutionSuccessRate = float64(successCount) / float64(total)
		summary.EXRate = float64(exCount) / float64(total)
		summary.AverageLatencyMs = float64(totalLatency) / float64(total)
		summary.AverageIterationCount = float64(totalIterations) / float64(total)
	}
	if retrievalEvaluated > 0 {
		summary.AveragePrecision = precisionSum / float64(retrievalEvaluated)
		summary.AverageRecall = recallSum / float64(retrievalEvaluated)
	}

	return &EvalModeResult{Mode: mode, Cases: caseResults, Summary: summary}, nil
}

func buildEvalRuntime(base *runtimecfg.Runtime, evalDBPath string) (*runtimecfg.Runtime, error) {
	metadataPath, err := config.MetadataDBPath(evalDBPath)
	if err != nil {
		return nil, err
	}

	rt := *base
	rt.DatabaseURL = evalDBPath
	rt.MetadataPath = metadataPath
	return &rt, nil
}

func prepareEvalMetadataStore(rt *runtimecfg.Runtime, log *slog.Logger) (db.Store, func(), error) {
	if err := os.Remove(rt.MetadataPath); err != nil && !os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("failed to reset eval metadata store: %w", err)
	}

	targetDB, err := sql.Open("sqlite3", rt.DatabaseURL)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open eval target database: %w", err)
	}
	defer targetDB.Close()

	storeDB, err := sql.Open("sqlite3", rt.MetadataPath)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open eval metadata store: %w", err)
	}

	cleanup := func() {
		_ = storeDB.Close()
	}

	store := db.NewSQLiteStore(storeDB, log)
	if err := store.InitSchema(); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("failed to initialize eval metadata schema: %w", err)
	}

	extractor := &db.DBExtractor{DB: targetDB, Driver: "sqlite3", Log: log}
	schemas, err := extractor.ExtractSchema()
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("failed to extract eval schema: %w", err)
	}

	if err := store.SaveTables(schemas); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("failed to save eval schema into metadata store: %w", err)
	}

	return store, cleanup, nil
}

func buildEvalLLMClients(rt *runtimecfg.Runtime, log *slog.Logger) (llm.Client, llm.Client, error) {
	provider := llm.Provider(rt.Provider)
	httpClient := &http.Client{Timeout: 120 * time.Second}

	askClient, err := llm.NewClient(llm.Config{
		Provider:     provider,
		BaseURL:      rt.OllamaBaseURL,
		APIKey:       rt.OpenRouterKey,
		Model:        rt.Models.SQL,
		SystemPrompt: llm.AskSystemPrompt,
		HTTPClient:   httpClient,
		Log:          log,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize eval ask client: %w", err)
	}

	repairClient, err := llm.NewClient(llm.Config{
		Provider:     provider,
		BaseURL:      rt.OllamaBaseURL,
		APIKey:       rt.OpenRouterKey,
		Model:        rt.Models.SQL,
		SystemPrompt: llm.RepairSystemPrompt,
		HTTPClient:   httpClient,
		Log:          log,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize eval repair client: %w", err)
	}

	return askClient, repairClient, nil
}

func summarizeTrace(trace *AskPipelineTrace) ([]string, int, int) {
	if trace == nil {
		return nil, 0, 0
	}

	toolSet := make(map[string]struct{})
	maxFull := 0
	maxPartial := 0

	for _, iter := range trace.Iterations {
		if iter.FullTables > maxFull {
			maxFull = iter.FullTables
		}
		if iter.PartialTables > maxPartial {
			maxPartial = iter.PartialTables
		}
		for _, tool := range iter.ToolCalls {
			if strings.TrimSpace(tool) == "" {
				continue
			}
			toolSet[tool] = struct{}{}
		}
	}

	tools := make([]string, 0, len(toolSet))
	for tool := range toolSet {
		tools = append(tools, tool)
	}
	sort.Strings(tools)
	return tools, maxFull, maxPartial
}

func executeAndHashQuery(db *sql.DB, query string) (string, error) {
	rows, err := db.Query(query)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return "", err
	}

	rowStrings := make([]string, 0)
	for rows.Next() {
		values := make([]any, len(columns))
		valuePtrs := make([]any, len(columns))
		for i := range values {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			return "", err
		}

		parts := make([]string, len(values))
		for i, v := range values {
			parts[i] = formatQueryValue(v)
		}
		rowStrings = append(rowStrings, strings.Join(parts, "\x1f"))
	}

	if err := rows.Err(); err != nil {
		return "", err
	}

	sort.Strings(rowStrings)
	h := sha256.New()
	_, _ = io.WriteString(h, strings.Join(columns, "\x1f"))
	_, _ = io.WriteString(h, "\n")
	for _, row := range rowStrings {
		_, _ = io.WriteString(h, row)
		_, _ = io.WriteString(h, "\n")
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

func normalizeTableSet(tables []string) []string {
	set := make(map[string]struct{}, len(tables))
	for _, t := range tables {
		normalized := strings.ToLower(strings.TrimSpace(t))
		if normalized == "" {
			continue
		}
		set[normalized] = struct{}{}
	}

	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

func computePrecisionRecall(retrieved, required []string) (float64, float64) {
	if len(required) == 0 {
		return 0, 1
	}

	retrievedSet := make(map[string]struct{}, len(retrieved))
	for _, t := range retrieved {
		retrievedSet[t] = struct{}{}
	}

	requiredSet := make(map[string]struct{}, len(required))
	for _, t := range required {
		requiredSet[t] = struct{}{}
	}

	intersection := 0
	for t := range retrievedSet {
		if _, ok := requiredSet[t]; ok {
			intersection++
		}
	}

	precision := 0.0
	if len(retrievedSet) > 0 {
		precision = float64(intersection) / float64(len(retrievedSet))
	}

	recall := float64(intersection) / float64(len(requiredSet))
	return precision, recall
}

func injectEvalIntentsAndEmbeddings(store db.Store, embedder llm.Client, embeddingModel string, log *slog.Logger) error {
	if strings.TrimSpace(embeddingModel) == "" {
		return fmt.Errorf("embedding model is required for eval intent injection")
	}

	tables, err := store.GetTables()
	if err != nil {
		return fmt.Errorf("failed to load eval metadata tables for intent injection: %w", err)
	}

	names := make([]string, 0, len(tables))
	tableByName := make(map[string]db.TableSchema, len(tables))
	for _, t := range tables {
		normalizedName := strings.ToLower(strings.TrimSpace(t.TableName))
		names = append(names, normalizedName)
		tableByName[normalizedName] = t
	}
	sort.Strings(names)
	totalHintUpdates := 0

	for _, tableName := range names {
		tableSchema := tableByName[tableName]
		intent := evalTableIntents[tableName]
		if strings.TrimSpace(intent) == "" {
			intent = defaultEvalIntentForTable(tableName)
		}

		if err := store.UpdateIntent(tableName, intent, "manual", 1.0); err != nil {
			return fmt.Errorf("failed to store intent for table %q: %w", tableName, err)
		}

		hintPairs, err := buildAndStoreEvalColumnHints(store, tableName, tableSchema.Columns)
		if err != nil {
			return fmt.Errorf("failed to store column semantic hints for table %q: %w", tableName, err)
		}
		totalHintUpdates += len(hintPairs)

		embeddingText := intent
		if len(hintPairs) > 0 {
			embeddingText += "\n\nColumn semantic hints:\n- " + strings.Join(hintPairs, "\n- ")
		}

		embedding, err := embedder.Embed(embeddingModel, embeddingText)
		if err != nil {
			return fmt.Errorf("failed to generate embedding for table %q: %w", tableName, err)
		}
		if len(embedding) == 0 {
			return fmt.Errorf("empty embedding returned for table %q", tableName)
		}

		if err := store.SaveEmbedding(tableName, embedding); err != nil {
			return fmt.Errorf("failed to store embedding for table %q: %w", tableName, err)
		}
	}

	if log != nil {
		log.Info("eval metadata intents and embeddings injected", "tables", len(names), "column_hints", totalHintUpdates, "embedding_model", embeddingModel)
	}

	return nil
}

func buildAndStoreEvalColumnHints(store db.Store, tableName string, columns []db.ColumnData) ([]string, error) {
	hintsByColumn, ok := evalColumnSemanticHints[tableName]
	if !ok || len(hintsByColumn) == 0 {
		return nil, nil
	}

	columnNames := make([]string, 0, len(columns))
	actualNameByLower := make(map[string]string, len(columns))
	for _, col := range columns {
		lower := strings.ToLower(strings.TrimSpace(col.Name))
		if lower == "" {
			continue
		}
		columnNames = append(columnNames, lower)
		actualNameByLower[lower] = col.Name
	}
	sort.Strings(columnNames)

	pairs := make([]string, 0, len(columnNames))
	for _, lowerCol := range columnNames {
		hint := strings.TrimSpace(hintsByColumn[lowerCol])
		if hint == "" {
			continue
		}

		actualName := actualNameByLower[lowerCol]
		if err := store.UpdateColumnHint(tableName, actualName, hint); err != nil {
			return nil, err
		}
		pairs = append(pairs, fmt.Sprintf("%s: %s", actualName, hint))
	}

	return pairs, nil
}

func defaultEvalIntentForTable(tableName string) string {
	cleanName := strings.TrimSpace(strings.ToLower(tableName))
	if cleanName == "" {
		cleanName = "unknown_table"
	}
	return fmt.Sprintf("Stores records for %s used in e-commerce analytics and query generation.", cleanName)
}
