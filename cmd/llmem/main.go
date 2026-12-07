package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MichielDean/LLMem/internal/config"
	"github.com/MichielDean/LLMem/internal/embed"
	"github.com/MichielDean/LLMem/internal/extract"
	"github.com/MichielDean/LLMem/internal/paths"
	"github.com/MichielDean/LLMem/internal/store"
	"github.com/spf13/cobra"
)

var (
	dbPath     string
	jsonOutput bool
)

func main() {
	rootCmd := &cobra.Command{
		Use:   "llmem",
		Short: "LLMem — structured memory for LLM agents",
		Long:  "LLMem provides persistent memory storage, search, and consolidation for LLM agents.",
	}

	rootCmd.PersistentFlags().StringVar(&dbPath, "db", "", "Path to the memory database (default: ~/.config/llmem/memory.db)")
	rootCmd.PersistentFlags().BoolVar(&jsonOutput, "json", false, "Output results as JSON")

	rootCmd.AddCommand(
		addCmd(),
		getCmd(),
		searchCmd(),
		listCmd(),
		updateCmd(),
		deleteCmd(),
		exportCmd(),
		importCmd(),
		extractCmd(nil),
		initCmd(),
		metricsCmd(),

		pinCmd(),
		unpinCmd(),
		briefCmd(),
		amendCmd(),
		curateCmd(),
		promoteCmd(),
		migrateTypesCmd(),

		backfillEmbeddingsCmd(),
	)

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

// resolveDBPath returns the configured database path.
func resolveDBPath() string {
	if dbPath != "" {
		return dbPath
	}
	return paths.GetDBPath()
}

// loadConfig loads the LLMem configuration from the default config path.
func loadConfig() (*config.Config, error) {
	cfg, err := config.LoadConfig(paths.GetConfigPath())
	if err != nil {
		return nil, fmt.Errorf("llmem: load config: %w", err)
	}
	return cfg, nil
}

// openStore creates a MemoryStore with vector search enabled.
func openStore() (*store.MemoryStore, error) {
	cfg := store.StoreConfig{
		DBPath: resolveDBPath(),
	}
	ms, err := store.NewMemoryStore(cfg)
	if err != nil {
		return nil, fmt.Errorf("llmem: failed to initialize store: %w", err)
	}
	return ms, nil
}

// extractCmd builds the "llmem extract" subcommand, which extracts candidate
// memories from text (or a file) using the configured Ollama extraction model
// and stores them. httpClient is an optional pre-configured HTTP client for
// test injection (httptest.NewServer). When nil, Ollama URLs are validated
// via urlvalidate.
func extractCmd(httpClient *http.Client) *cobra.Command {
	var (
		textVal    string
		fileVal    string
		dryRunVal  bool
		autoPinVal bool
	)
	cmd := &cobra.Command{
		Use:   "extract",
		Short: "Extract memories from text using the configured Ollama extraction model",
		RunE: func(cmd *cobra.Command, args []string) error {
			// Exactly one of --text / --file is required.
			if textVal != "" && fileVal != "" {
				return fmt.Errorf("llmem: extract: --text and --file are mutually exclusive")
			}
			if textVal == "" && fileVal == "" {
				return fmt.Errorf("llmem: extract: exactly one of --text or --file is required")
			}

			source := textVal
			if fileVal != "" {
				resolvedFile, err := filepath.Abs(fileVal)
				if err != nil {
					return fmt.Errorf("llmem: extract: resolve file path: %w", err)
				}
				if paths.IsBlockedPath(resolvedFile) {
					return fmt.Errorf("llmem: extract: file path targets a blocked system directory: %s", resolvedFile)
				}
				info, err := os.Stat(resolvedFile)
				if err != nil {
					return fmt.Errorf("llmem: extract: stat file: %w", err)
				}
				if info.Size() > 10*1024*1024 {
					return fmt.Errorf("llmem: extract: file too large (max 10 MiB): %s", resolvedFile)
				}
				data, err := os.ReadFile(resolvedFile)
				if err != nil {
					return fmt.Errorf("llmem: extract: read file: %w", err)
				}
				source = string(data)
			}

			cfg, err := loadConfig()
			if err != nil {
				return fmt.Errorf("llmem: extract: load config: %w", err)
			}

			extractEngine, err := extract.NewExtractionEngine(extract.ExtractionConfig{
				Model:      cfg.Memory.ExtractModel,
				BaseURL:    cfg.Memory.OllamaURL,
				HTTPClient: httpClient,
			})
			if err != nil {
				return fmt.Errorf("llmem: extract: failed to create extraction engine: %w", err)
			}

			availCtx, availCancel := context.WithTimeout(context.Background(), 5*time.Second)
			available := extractEngine.CheckAvailable(availCtx)
			availCancel()
			if !available {
				slog.Warn("llmem: extract: extraction model unavailable, skipping",
					"model", cfg.Memory.ExtractModel,
					"ollama_url", cfg.Memory.OllamaURL)
				return nil
			}

			extracted := extractEngine.Extract(context.Background(), source)

			// Embedding engine is only constructed when an embed model is configured.
			var embedEngine *embed.EmbeddingEngine
			if cfg.Memory.EmbedModel != "" {
				embedEngine, err = embed.NewEmbeddingEngine(embed.EmbeddingConfig{
					Model:      cfg.Memory.EmbedModel,
					BaseURL:    cfg.Memory.OllamaURL,
					HTTPClient: httpClient,
				})
				if err != nil {
					slog.Warn("llmem: extract: failed to create embedding engine, storing without embeddings", "error", err)
					embedEngine = nil
				}
			}

			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			for _, item := range extracted {
				memType, _ := item["type"].(string)
				content, _ := item["content"].(string)
				if content == "" || memType == "" {
					slog.Debug("llmem: extract: skipping extracted item with missing type or content",
						"type", memType, "has_content", content != "")
					continue
				}
				confidence, _ := item["confidence"].(float64)
				if dryRunVal {
					if err := printMemoryOutput(&store.Memory{
						Type:       memType,
						Content:    content,
						Confidence: confidence,
						Source:     "extract",
					}); err != nil {
						return fmt.Errorf("llmem: extract: print memory: %w", err)
					}
					continue
				}
				var embedding []byte
				if embedEngine != nil {
					vec, embedErr := embedEngine.Embed(context.Background(), content)
					if embedErr != nil {
						slog.Warn("llmem: extract: failed to embed", "type", memType, "error", embedErr)
					} else {
						embedding = store.VecToBytes(vec)
					}
				}
				id, addErr := ms.Add(context.Background(), store.AddParams{
					Type:       memType,
					Content:    content,
					Source:     "extract",
					Confidence: confidence,
					Embedding:  embedding,
				})
				if addErr != nil {
					if errors.Is(addErr, store.ErrUnregisteredType) {
						slog.Debug("llmem: extract: skipping memory with unregistered type", "type", memType)
						continue
					}
					return fmt.Errorf("llmem: extract: store memory of type %q: %w", memType, addErr)
				}
				storedMem, getErr := ms.Get(context.Background(), id, false)
				if getErr != nil || storedMem == nil {
					slog.Warn("llmem: extract: failed to fetch stored memory for output", "id", id, "error", getErr)
					continue
				}
				if autoPinVal && storedMem.Type == "stable" {
					if _, pinErr := ms.Pin(context.Background(), id); pinErr != nil {
						slog.Warn("llmem: extract: auto-pin failed", "id", id, "error", pinErr)
					} else {
						storedMem.Pinned = true
					}
				}
				if err := printMemoryOutput(storedMem); err != nil {
					return fmt.Errorf("llmem: extract: print memory: %w", err)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&textVal, "text", "", "Text to extract memories from")
	cmd.Flags().StringVar(&fileVal, "file", "", "Read text from file (max 10 MiB)")
	cmd.Flags().BoolVar(&dryRunVal, "dry-run", false, "Extract and print, but store nothing")
	cmd.Flags().BoolVar(&autoPinVal, "auto-pin", false, "Pin extracted stable memories (stated preferences — briefs every session)")
	return cmd
}

// printMemoryOutput renders a memory to stdout in the format selected by --json.
// JSON marshal errors are returned (and thus propagated to RunE) rather than
// being silently swallowed. Never returns an error in human-readable mode.
func printMemoryOutput(m *store.Memory) error {
	if jsonOutput {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(m)
	}
	fmt.Printf("%s [%s] %.2f %s\n", m.ID, m.Type, m.Confidence, m.Content)
	return nil
}

func addCmd() *cobra.Command {
	var (
		typeVal       string
		contentVal    string
		summaryVal    string
		sourceVal     string
		confidenceVal float64
		validUntilVal string
		metadataVal   string
		fileVal       string
		pinVal        bool
	)
	cmd := &cobra.Command{
		Use:   "add",
		Short: "Add a new memory",
		RunE: func(cmd *cobra.Command, args []string) error {
			if fileVal != "" {
				resolvedFile, err := filepath.Abs(fileVal)
				if err != nil {
					return fmt.Errorf("llmem: add: resolve file path: %w", err)
				}
				if paths.IsBlockedPath(resolvedFile) {
					return fmt.Errorf("llmem: add: file path targets a blocked system directory: %s", resolvedFile)
				}
				data, err := os.ReadFile(resolvedFile)
				if err != nil {
					return fmt.Errorf("llmem: add: read file: %w", err)
				}
				contentVal = string(data)
			}
			if contentVal == "" {
				return fmt.Errorf("llmem: add: content is required (use --content or --file)")
			}

			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			var metadata map[string]any
			if metadataVal != "" {
				if err := json.Unmarshal([]byte(metadataVal), &metadata); err != nil {
					return fmt.Errorf("llmem: add: invalid metadata JSON: %w", err)
				}
			}

			id, err := ms.Add(context.Background(), store.AddParams{
				Type:       typeVal,
				Content:    contentVal,
				Summary:    summaryVal,
				Source:     sourceVal,
				Confidence: confidenceVal,
				ValidUntil: validUntilVal,
				Metadata:   metadata,
			})
			if err != nil {
				return err
			}
			if pinVal {
				ok, err := ms.Pin(context.Background(), id)
				if err != nil {
					return fmt.Errorf("llmem: add: pin: %w", err)
				}
				if !ok {
					return fmt.Errorf("llmem: add: pin failed for %s", id)
				}
				fmt.Printf("%s (pinned)\n", id)
				return nil
			}
			fmt.Println(id)
			return nil
		},
	}
	cmd.Flags().StringVar(&typeVal, "type", "stable", "Memory type")
	cmd.Flags().StringVar(&contentVal, "content", "", "Memory content")
	cmd.Flags().StringVar(&summaryVal, "summary", "", "Memory summary")
	cmd.Flags().StringVar(&sourceVal, "source", "manual", "Memory source")
	cmd.Flags().Float64Var(&confidenceVal, "confidence", 0.8, "Confidence score (0.0-1.0)")
	cmd.Flags().StringVar(&validUntilVal, "valid-until", "", "ISO 8601 timestamp for validity expiration")
	cmd.Flags().StringVar(&metadataVal, "metadata", "", "JSON metadata")
	cmd.Flags().StringVar(&fileVal, "file", "", "Read content from file")
	cmd.Flags().BoolVar(&pinVal, "pin", false, "Pin after adding (stable only — pinned memories are TTL-exempt and always in the briefing)")
	return cmd
}

func getCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get <id>",
		Short: "Get a memory by ID",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			mem, err := ms.Get(context.Background(), args[0], false)
			if err != nil {
				return err
			}
			if mem == nil {
				return fmt.Errorf("llmem: get: memory %s not found", args[0])
			}
			data, err := json.MarshalIndent(mem, "", "  ")
			if err != nil {
				return err
			}
			fmt.Println(string(data))
			return nil
		},
	}
}

func searchCmd() *cobra.Command {
	var (
		typeVal      string
		limitVal     int
		validOnly    bool
		ftsOnly      bool
		semanticOnly bool
	)
	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Search memories",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			results, err := ms.Search(context.Background(), store.SearchParams{
				Query:        args[0],
				Type:         typeVal,
				ValidOnly:    validOnly,
				Limit:        limitVal,
				FTSOnly:      ftsOnly,
				SemanticOnly: semanticOnly,
			})
			if err != nil {
				return err
			}
			ids := make([]string, len(results))
			for i, m := range results {
				ids[i] = m.ID
			}
			if len(ids) > 0 {
				if _, err := ms.TouchBatch(context.Background(), ids); err != nil {
					slog.Debug("llmem: search: failed to touch results", "error", err)
				}
			}
			for _, m := range results {
				if err := printMemoryOutput(m); err != nil {
					return fmt.Errorf("llmem: search: print result: %w", err)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&typeVal, "type", "", "Filter by memory type")
	cmd.Flags().IntVar(&limitVal, "limit", 20, "Maximum results")
	cmd.Flags().BoolVar(&validOnly, "valid-only", false, "Only show valid memories")
	cmd.Flags().BoolVar(&ftsOnly, "fts-only", false, "FTS search only")
	cmd.Flags().BoolVar(&semanticOnly, "semantic-only", false, "Semantic search only")
	return cmd
}

func listCmd() *cobra.Command {
	var (
		typeVal  string
		limitVal int
		allVal   bool
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List memories",
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			validOnly := !allVal
			results, err := ms.Search(context.Background(), store.SearchParams{
				Type:      typeVal,
				ValidOnly: validOnly,
				Limit:     limitVal,
			})
			if err != nil {
				return err
			}
			ids := make([]string, len(results))
			for i, m := range results {
				ids[i] = m.ID
			}
			if len(ids) > 0 {
				if _, err := ms.TouchBatch(context.Background(), ids); err != nil {
					slog.Debug("llmem: list: failed to touch results", "error", err)
				}
			}
			for _, m := range results {
				if err := printMemoryOutput(m); err != nil {
					return fmt.Errorf("llmem: list: print result: %w", err)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&typeVal, "type", "", "Filter by memory type")
	cmd.Flags().IntVar(&limitVal, "limit", 100, "Maximum results")
	cmd.Flags().BoolVar(&allVal, "all", false, "Show all memories including expired")
	return cmd
}

func updateCmd() *cobra.Command {
	var (
		contentVal    string
		summaryVal    string
		confidenceVal float64
		validUntilVal string
		metadataVal   string
	)
	cmd := &cobra.Command{
		Use:   "update <id>",
		Short: "Update a memory",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			params := store.UpdateParams{ID: args[0]}
			if cmd.Flags().Changed("content") {
				params.Content = &contentVal
			}
			if cmd.Flags().Changed("summary") {
				params.Summary = &summaryVal
			}
			if cmd.Flags().Changed("confidence") {
				params.Confidence = &confidenceVal
			}
			if cmd.Flags().Changed("valid-until") {
				params.ValidUntil = &validUntilVal
			}
			if metadataVal != "" {
				var metadata map[string]any
				if err := json.Unmarshal([]byte(metadataVal), &metadata); err != nil {
					return fmt.Errorf("llmem: update: invalid metadata JSON: %w", err)
				}
				params.Metadata = metadata
			}

			ok, err := ms.Update(context.Background(), params)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("llmem: update: memory %s not found", args[0])
			}
			fmt.Printf("Updated %s\n", args[0])
			return nil
		},
	}
	cmd.Flags().StringVar(&contentVal, "content", "", "New content")
	cmd.Flags().StringVar(&summaryVal, "summary", "", "New summary")
	cmd.Flags().Float64Var(&confidenceVal, "confidence", 0, "New confidence score")
	cmd.Flags().StringVar(&validUntilVal, "valid-until", "", "New validity expiration")
	cmd.Flags().StringVar(&metadataVal, "metadata", "", "New JSON metadata")
	return cmd
}

func deleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <id>",
		Short: "Delete a memory",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			ok, err := ms.Delete(context.Background(), args[0])
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("llmem: delete: memory %s not found", args[0])
			}
			fmt.Printf("Deleted %s\n", args[0])
			return nil
		},
	}
}

func exportCmd() *cobra.Command {
	var (
		outputVal string
		limitVal  int
	)
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export memories as JSON",
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			var limit *int
			if cmd.Flags().Changed("limit") {
				limit = &limitVal
			}

			memories, err := ms.ExportAll(context.Background(), limit)
			if err != nil {
				return err
			}

			data, err := json.MarshalIndent(memories, "", "  ")
			if err != nil {
				return err
			}

			if outputVal != "" {
				resolved, err := paths.ValidateWritePath(outputVal, "export output")
				if err != nil {
					return fmt.Errorf("llmem: export: %w", err)
				}
				if err := os.WriteFile(resolved, data, 0600); err != nil {
					return fmt.Errorf("llmem: export: write: %w", err)
				}
				fmt.Printf("Exported %d memories to %s\n", len(memories), resolved)
			} else {
				fmt.Println(string(data))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&outputVal, "output", "", "Output file path")
	cmd.Flags().IntVar(&limitVal, "limit", 10000, "Maximum memories to export")
	return cmd
}

func importCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "import <file>",
		Short: "Import memories from JSON file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			// Validate file path
			resolved, err := paths.ValidateWritePath(args[0], "import file")
			if err != nil {
				return fmt.Errorf("llmem: import: %w", err)
			}

			// Check file size (max 10 MiB)
			info, err := os.Stat(resolved)
			if err != nil {
				return fmt.Errorf("llmem: import: stat: %w", err)
			}
			if info.Size() > 10*1024*1024 {
				return fmt.Errorf("llmem: import: file too large (max 10 MiB)")
			}

			data, err := os.ReadFile(resolved)
			if err != nil {
				return fmt.Errorf("llmem: import: read: %w", err)
			}

			var memories []store.ImportMemory
			if err := json.Unmarshal(data, &memories); err != nil {
				return fmt.Errorf("llmem: import: parse JSON: %w", err)
			}

			count, err := ms.ImportMemories(context.Background(), memories)
			if err != nil {
				return err
			}
			fmt.Printf("Imported %d memories\n", count)
			return nil
		},
	}
}

func initCmd() *cobra.Command {
	var (
		ollamaURLVal string
		forceVal     bool
	)
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize LLMem configuration and database",
		RunE: func(cmd *cobra.Command, args []string) error {
			// Migrate from ~/.lobsterdog/ if applicable
			migrated, err := paths.MigrateFromLobsterdog()
			if err != nil {
				slog.Warn("llmem: init: migration check failed", "error", err)
			}
			if migrated {
				fmt.Println("Migrated data from ~/.lobsterdog/ to ~/.config/llmem/")
			}

			// Create home directory
			homeDir := paths.GetHomeDir()
			if err := os.MkdirAll(homeDir, 0700); err != nil {
				return fmt.Errorf("llmem: init: create home directory: %w", err)
			}

			// Write config
			configPath := paths.GetConfigPath()
			defaultCfg := map[string]any{
				"memory": map[string]any{
					"ollama_url":  defaultIfEmpty(ollamaURLVal, "http://localhost:11434"),
					"embed_model": "nomic-embed-text",
				},
			}
			written, err := config.WriteConfigYAML(configPath, defaultCfg, forceVal)
			if err != nil {
				return fmt.Errorf("llmem: init: write config: %w", err)
			}
			if written {
				fmt.Printf("Created config at %s\n", configPath)
			} else {
				fmt.Printf("Config already exists at %s (use --force to overwrite)\n", configPath)
			}

			// Initialize database
			dbPathVal := paths.GetDBPath()
			ms, err := store.NewMemoryStore(store.StoreConfig{
				DBPath:     dbPathVal,
				DisableVec: true,
			})
			if err != nil {
				return fmt.Errorf("llmem: init: create database: %w", err)
			}
			ms.Close()
			fmt.Printf("Created database at %s\n", dbPathVal)

			return nil
		},
	}
	cmd.Flags().StringVar(&ollamaURLVal, "ollama-url", "", "Ollama base URL")
	cmd.Flags().BoolVar(&forceVal, "force", false, "Overwrite existing config")
	return cmd
}

func metricsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "metrics",
		Short: "Report embedding quality metrics",
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			count, err := ms.CountEmbeddings(context.Background())
			if err != nil {
				return err
			}
			fmt.Printf("Embeddings: %d\n", count)
			return nil
		},
	}
}

// writePinTarget validates a skill target name and records it as the pin's
// promotion destination (promoteTargetMetaKey metadata). subcmd is the CLI
// subcommand issuing the write ("pin" or "amend") used in the error prefix.
// Validation failure returns an invalid target error; a metadata write
// failure is wrapped with target write context while the pin itself stays
// applied, so re-running the pin/retarget is idempotent.
func writePinTarget(ctx context.Context, w metadataWriter, subcmd, id, target string) error {
	if !validSkillTarget(target) {
		return fmt.Errorf("llmem: %s: invalid target: %s", subcmd, target)
	}
	if err := w.UpdateMetadata(ctx, id, map[string]any{promoteTargetMetaKey: target}); err != nil {
		return fmt.Errorf("llmem: %s: target write: %w", subcmd, err)
	}
	return nil
}

func pinCmd() *cobra.Command {
	var target string
	cmd := &cobra.Command{
		Use:   "pin <id>",
		Short: "Pin a stable memory (exempt from TTL pruning)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			ctx := context.Background()
			if target != "" && !validSkillTarget(target) {
				return fmt.Errorf("llmem: pin: invalid target: %s", target)
			}
			ok, err := ms.Pin(ctx, args[0])
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("llmem: pin: memory %s not found", args[0])
			}
			if target != "" {
				if err := writePinTarget(ctx, ms, "pin", args[0], target); err != nil {
					return err
				}
			}
			fmt.Printf("Pinned %s\n", args[0])
			return nil
		},
	}
	cmd.Flags().StringVar(&target, "target", "", "Record this skill directory name as the pin's promotion destination (promote --target at promote time still wins; re-running with a new target re-targets the pin; no path separators)")
	return cmd
}

func unpinCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "unpin <id>",
		Short: "Unpin a stable memory (re-enables TTL pruning)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			ok, err := ms.Unpin(context.Background(), args[0])
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("llmem: unpin: memory %s not found", args[0])
			}
			fmt.Printf("Unpinned %s\n", args[0])
			return nil
		},
	}
}

func briefCmd() *cobra.Command {
	var maxLines int
	cmd := &cobra.Command{
		Use:   "brief",
		Short: "Generate and display the session briefing",
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			cfg := store.DefaultBriefingConfig()
			if maxLines > 0 {
				cfg.MaxLines = maxLines
			}

			b, err := ms.GenerateBriefing(context.Background(), cfg)
			if err != nil {
				return err
			}
			fmt.Print(b.Format())
			return nil
		},
	}
	cmd.Flags().IntVar(&maxLines, "max-lines", 0, "Maximum lines in briefing (default: 25)")
	return cmd
}

func amendCmd() *cobra.Command {
	var (
		volatileText string
		pinIDs       []string
		unpinIDs     []string
		pruneOnly    bool
		pinTarget    string
	)
	cmd := &cobra.Command{
		Use:   "amend",
		Short: "Session-end cycle: update volatile state, manage pins, prune expired, regenerate briefing",
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			ctx := context.Background()

			// 1. Update volatile state
			if volatileText != "" {
				_, err := ms.Add(ctx, store.AddParams{
					Type:    "volatile",
					Content: volatileText,
					Source:  "amend",
				})
				if err != nil {
					return fmt.Errorf("llmem: amend: add volatile: %w", err)
				}
				fmt.Println("Updated volatile state")
			}

			// 2. Pin memories
			for _, id := range pinIDs {
				ok, err := ms.Pin(ctx, id)
				if err != nil {
					slog.Warn("llmem: amend: pin failed", "id", id, "error", err)
					continue
				}
				if ok {
					if pinTarget != "" {
						if terr := writePinTarget(ctx, ms, "amend", id, pinTarget); terr != nil {
							slog.Warn("llmem: amend: pin target failed", "id", id, "error", terr)
							continue
						}
					}
					fmt.Printf("Pinned %s\n", id)
				} else {
					slog.Warn("llmem: amend: pin: memory not found", "id", id)
				}
			}

			// 3. Unpin memories
			for _, id := range unpinIDs {
				ok, err := ms.Unpin(ctx, id)
				if err != nil {
					slog.Warn("llmem: amend: unpin failed", "id", id, "error", err)
					continue
				}
				if ok {
					fmt.Printf("Unpinned %s\n", id)
				} else {
					slog.Warn("llmem: amend: unpin: memory not found", "id", id)
				}
			}

			// 4. Prune expired
			pruned, err := ms.PruneExpired(ctx)
			if err != nil {
				return fmt.Errorf("llmem: amend: prune: %w", err)
			}
			if pruned > 0 {
				fmt.Printf("Pruned %d expired memories\n", pruned)
			}

			// 5. Output updated briefing (unless prune-only)
			if !pruneOnly {
				b, err := ms.GenerateBriefing(ctx, store.DefaultBriefingConfig())
				if err != nil {
					return fmt.Errorf("llmem: amend: briefing: %w", err)
				}
				fmt.Print(b.Format())
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&volatileText, "volatile", "", "Update volatile session-state memory with this content")
	cmd.Flags().StringArrayVar(&pinIDs, "pin", nil, "Pin a stable memory by ID (repeatable)")
	cmd.Flags().StringVar(&pinTarget, "pin-target", "", "Record this skill directory name as the promotion destination for every --pin id in this invocation (pin one rule per invocation when a target applies)")
	cmd.Flags().StringArrayVar(&unpinIDs, "unpin", nil, "Unpin a stable memory by ID (repeatable)")
	cmd.Flags().BoolVar(&pruneOnly, "prune-only", false, "Only run TTL pruning, skip briefing output")
	return cmd
}

func curateCmd() *cobra.Command {
	var (
		autoPinRounds int
		pruneVal      bool
	)
	cmd := &cobra.Command{
		Use:   "curate",
		Short: "Nightly maintenance: prune expired, dedup near-duplicate pins, flag conflicts, emit promotion candidates",
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()
			ctx := context.Background()

			return recordRun(ms, &store.RecordParams{Command: store.MaintenanceCommandCurate},
				func() (store.MaintenanceRunCounts, store.MaintenanceOutcome, error) {
					counts := store.MaintenanceRunCounts{}
					var pruned int
					if pruneVal {
						p, pErr := ms.PruneExpired(ctx)
						if pErr != nil {
							return counts, "", fmt.Errorf("llmem: curate: prune: %w", pErr)
						}
						pruned = p
					}

					// 1. Promoted-dup guard: reject pinned near-duplicates of promoted
					//    pins (pinned or tombstoned) BEFORE any other dedup, so the
					//    guard is the single owner of promoted-dup resolution: rejected
					//    pins neither bump curate_runs nor enter the queue, and the
					//    promoted side is never unpinned. Rejections surface in stdout
					//    and the PROMOTION QUEUE so wording nuance can be merged while
					//    the tombstoned duplicate is still searchable.
					pins, gErr := ms.ListPinned(ctx)
					if gErr != nil {
						return counts, "", fmt.Errorf("llmem: curate: promoted-dup: %w", gErr)
					}
					promoted, gErr := promotedPins(ctx, ms)
					if gErr != nil {
						return counts, "", fmt.Errorf("llmem: curate: promoted-dup: %w", gErr)
					}
					dups := promotedDuplicatePins(pins, promoted, curateDedupThreshold)
					rejected := rejectPromotedDuplicates(ctx, ms, dups)

					// 2. Dedup near-duplicate pinned memories (token-overlap Jaccard,
					//    threshold from migrate-types validation) among non-promoted
					//    pairs; the guard above already resolved everything involving
					//    a promoted pin.
					deduped, err := dedupPinned(ctx, ms)
					if err != nil {
						return counts, "", fmt.Errorf("llmem: curate: dedup: %w", err)
					}

					// 3. Report potential conflict pairs among pins (resolved semantically
					//    by the session agent from the briefing — no keyword auto-tombstoning).
					conflicts, pairs, err := flagPinConflicts(ctx, ms)
					if err != nil {
						return counts, "", fmt.Errorf("llmem: curate: conflicts: %w", err)
					}

					// 4. Promotion candidates: non-conflicted pins that are not already promoted,
					//    tracked via a per-pin round counter in metadata.
					candidates, err := promotionCandidates(ctx, ms, autoPinRounds)
					if err != nil {
						return counts, "", fmt.Errorf("llmem: curate: candidates: %w", err)
					}
					counts.CandidatesChecked = len(candidates)

					// 5. Write a volatile work-queue memory so the next briefing surfaces
					//    promotions AND conflict resolutions to the session agent automatically.
					queueParts := []string{}
					if len(candidates) > 0 {
						queueParts = append(queueParts, fmt.Sprintf("SYSTEM PROMOTES (%d) these pins automatically during the nightly sweep — the session agent does not write skill files; review duties: resolve any flagged conflicts, verify the promoted rules' wording for accuracy, and assign a better target where the auto-resolved skill is wrong, via llmem update <id> --metadata {\"promote_target\":\"<skill>\"}: %s",
							len(candidates), strings.Join(candidates, ", ")))
					}
					if len(pairs) > 0 {
						queueParts = append(queueParts, fmt.Sprintf("RESOLVE CONFLICTS (%d): inspect these pinned pairs for contradiction; supersede the stale one, keep both if consistent: %s",
							len(pairs), strings.Join(pairs, "; ")))
					}
					if len(dups) > 0 {
						queueParts = append(queueParts, promotedDupQueueLine(dups))
					}
					if len(queueParts) > 0 {
						summary := "PROMOTION QUEUE — " + strings.Join(queueParts, " | ")
						if _, addErr := ms.Add(ctx, store.AddParams{
							Type:       "volatile",
							Content:    summary,
							Source:     "curator",
							Confidence: 0.9,
						}); addErr != nil {
							slog.Warn("llmem: curate: failed to write queue memory", "error", addErr)
						}
					}

					fmt.Printf("curate: pruned=%d deduped=%d conflicts=%d rejected=%d candidates=%d\n", pruned, deduped, conflicts, rejected, len(candidates))
					for _, line := range promotedDupStdoutLines(dups) {
						fmt.Printf("%s\n", line)
					}
					for _, id := range candidates {
						fmt.Printf("  candidate: %s\n", id)
					}

					outcome := store.MaintenanceOutcomeSuccess
					if pruned+deduped+conflicts+rejected+len(candidates) == 0 {
						outcome = store.MaintenanceOutcomeSkippedEmpty
					}
					return counts, outcome, nil
				})
		},
	}
	cmd.Flags().IntVar(&autoPinRounds, "auto-pin-rounds", 3, "Curator runs a pin must survive before becoming a promotion candidate")
	cmd.Flags().BoolVar(&pruneVal, "prune", true, "Prune expired memories as part of curation")
	return cmd
}

// curateDedupThreshold is the tokenOverlap Jaccard score above which two pins
// are near-duplicates. Mirrors the store-layer migrate threshold
// (internal/store/migrate.go:154 similarityThreshold) at the command layer;
// the store const is not exported, so the coupling is documented, not imported.
const curateDedupThreshold = 0.85

// dedupPinned merges near-duplicate pinned memories: token-overlap Jaccard
// >= curateDedupThreshold unpins the newer duplicate (tombstone semantics —
// searchable, ages out of briefing). Pairs involving a promoted pin are
// skipped: the promoted-dup guard in curateCmd (step 1) is the single owner
// of promoted-dup resolution, and a promoted pin is never unpinned here.
func dedupPinned(ctx context.Context, ms *store.MemoryStore) (int, error) {
	pins, err := ms.ListPinned(ctx)
	if err != nil {
		return 0, err
	}
	merged := 0
	mergd := make(map[string]bool)
	for i := 0; i < len(pins); i++ {
		if mergd[pins[i].ID] {
			continue
		}
		for j := i + 1; j < len(pins); j++ {
			if mergd[pins[j].ID] {
				continue
			}
			if _, promotedI, _ := pinPromotionMeta(pins[i]); promotedI {
				continue
			}
			if _, promotedJ, _ := pinPromotionMeta(pins[j]); promotedJ {
				continue
			}
			if tokenOverlap(pins[i].Content, pins[j].Content) >= curateDedupThreshold {
				// Non-promoted pair: the newer (j) side is unpinned.
				victim := pins[j]
				if _, err := ms.Unpin(ctx, victim.ID); err != nil {
					slog.Warn("llmem: curate: dedup: unpin duplicate failed", "id", victim.ID, "error", err)
					continue
				}
				mergd[victim.ID] = true
				merged++
			}
		}
	}
	return merged, nil
}

// flagPinConflicts lists pinned pairs sharing topic keywords — reported, not resolved.
// Keyword auto-supersession is deliberately NOT done here (prototype showed keyword
// matching false-flags, e.g. "writ" hitting "write"). The session agent resolves flagged
// pairs with LLM judgment during its next briefing; zero user involvement.
func flagPinConflicts(ctx context.Context, ms *store.MemoryStore) (conflicts int, pairs []string, err error) {
	pins, err := ms.ListPinned(ctx)
	if err != nil {
		return 0, nil, err
	}
	for i := 0; i < len(pins); i++ {
		for j := i + 1; j < len(pins); j++ {
			ov := tokenOverlap(pins[i].Content, pins[j].Content)
			if ov >= 0.45 && ov < curateDedupThreshold {
				pairs = append(pairs, pins[i].ID+" vs "+pins[j].ID)
				conflicts++
			}
		}
	}
	return conflicts, pairs, nil
}

// promotedPins returns every stable memory carrying promoted metadata —
// whether currently pinned or tombstoned by the post-promotion unpin (Unpin
// leaves the row in the store with a recomputed TTL). The full-store sweep is
// what lets the promoted-dup guard also catch near-duplicates of rules that
// were promoted and tombstoned in an earlier curate run. Expired tombstones
// are pruned earlier in the same run, so the sweep sees only live rows.
func promotedPins(ctx context.Context, ms *store.MemoryStore) ([]*store.Memory, error) {
	total, err := ms.Count(ctx, false)
	if err != nil {
		return nil, err
	}
	all, err := ms.ListAll(ctx, store.ListParams{Type: "stable", ValidOnly: false, Limit: total + 1})
	if err != nil {
		return nil, err
	}
	var promoted []*store.Memory
	for _, m := range all {
		if _, isPromoted, _ := pinPromotionMeta(m); isPromoted {
			promoted = append(promoted, m)
		}
	}
	return promoted, nil
}

// promotedDuplicatePins returns the pinned memories that are NOT promoted and
// whose tokenOverlap with some promoted memory is >= threshold. Both sides
// come from the caller: pins from ListPinned, promoted from promotedPins
// (pinned or tombstoned). Pure: it reads memories only and never mutates
// them or their Metadata. The returned map pairs each rejected pin id with
// the promoted pin id it duplicates — when multiple promoted memories
// qualify, the first in promoted slice order wins (deterministic). Returns
// an empty (non-nil) map when no promoted memories exist or nothing
// qualifies; keys are never a promoted pin's own id.
// Precondition: threshold in [0, 1].
func promotedDuplicatePins(pins []*store.Memory, promoted []*store.Memory, threshold float64) map[string]string {
	rejects := map[string]string{}
	for _, m := range pins {
		if _, isPromoted, _ := pinPromotionMeta(m); isPromoted {
			continue
		}
		for _, p := range promoted {
			if tokenOverlap(m.Content, p.Content) >= threshold {
				rejects[m.ID] = p.ID
				break
			}
		}
	}
	return rejects
}

// rejectPromotedDuplicates unpins every key of rejects (dup id -> promoted id),
// per-pin warn-and-continue on failure: a failed unpin leaves the pin in the
// next run's guard (fail-open, matching dedupPinned's per-pin behavior).
// Values are never unpinned. Returns the count of pins whose Unpin completed
// without error. Precondition: rejects maps only non-promoted pin ids to
// promoted pin ids — satisfied by promotedDuplicatePins.
func rejectPromotedDuplicates(ctx context.Context, ms *store.MemoryStore, rejects map[string]string) int {
	unpinned := 0
	for id := range rejects {
		if _, err := ms.Unpin(ctx, id); err != nil {
			slog.Warn("llmem: curate: promoted-dup: unpin failed", "id", id, "error", err)
			continue
		}
		unpinned++
	}
	return unpinned
}

// promotedDupQueueLine formats the PROMOTION QUEUE part for rejected
// duplicates: the single owner of the MERGE DUP message shape — queue
// assembly in curateCmd appends it verbatim, never re-formats it.
func promotedDupQueueLine(dups map[string]string) string {
	ids := promotedDupIDs(dups)
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("%s duplicate of promoted %s — tombstoned; merge any wording nuance into the promoted rule's skill-file section before it ages out", id, dups[id]))
	}
	return fmt.Sprintf("MERGE DUP (%d): %s", len(ids), strings.Join(parts, "; "))
}

// promotedDupStdoutLines formats one stdout rejection line per duplicate,
// in deterministic id order.
func promotedDupStdoutLines(dups map[string]string) []string {
	ids := promotedDupIDs(dups)
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, fmt.Sprintf("  rejected: %s duplicate-of %s", id, dups[id]))
	}
	return out
}

// promotedDupIDs returns the duplicate (key) ids of dups sorted for
// deterministic reporting.
func promotedDupIDs(dups map[string]string) []string {
	ids := make([]string, 0, len(dups))
	for id := range dups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// promotionCandidates returns pins eligible for auto-promotion into instruction files:
// a pin must survive `rounds` curator runs without being deduped/superseded.
// Round counting lives in metadata ("curate_runs"), bumped on each run.
// Call order is bump-then-select: the round bump runs per pin BEFORE the
// eligibility check, so a pin bumped past the threshold this run is selected
// on its post-bump count. A failed metadata bump is warn-and-continue: the
// pin is still selected using the bumped in-memory count.
func promotionCandidates(ctx context.Context, ms *store.MemoryStore, rounds int) ([]string, error) {
	pins, err := ms.ListPinned(ctx)
	if err != nil {
		return nil, err
	}
	for _, m := range pins {
		bumpPinRounds(ctx, ms, m)
	}
	// Candidates persist across runs so they accumulate in the queue; llmem promote
	// marks metadata {"promoted": true} on each pin after its rule text lands in a skill.
	eligible := selectPromotable(pins, rounds)
	out := make([]string, 0, len(eligible))
	for _, m := range eligible {
		out = append(out, m.ID)
	}
	return out, nil
}

// pinPromotionMeta copies a memory's metadata and extracts the promotion
// fields in one place: the merged map, whether the pin is already promoted,
// and its curate_runs count (JSON-float, zero when absent or unparseable).
func pinPromotionMeta(m *store.Memory) (meta map[string]any, promoted bool, runs int) {
	meta = map[string]any{}
	for k, v := range m.Metadata {
		meta[k] = v
	}
	if v, ok := meta["curate_runs"].(float64); ok {
		runs = int(v)
	}
	return meta, meta["promoted"] == true, runs
}

// bumpPinRounds increments a pin's curate_runs count: in memory first, then
// persisted. Promoted pins are skipped entirely (curate never re-bumps them).
// The in-memory bump happens unconditionally so selection uses the bumped
// count even when the store write fails (failures are warned and dropped).
func bumpPinRounds(ctx context.Context, w metadataWriter, m *store.Memory) {
	meta, promoted, runs := pinPromotionMeta(m)
	if promoted {
		return
	}
	runs++
	meta["curate_runs"] = float64(runs)
	m.Metadata = meta
	if err := w.UpdateMetadata(ctx, m.ID, meta); err != nil {
		slog.Warn("llmem: curate: metadata bump failed", "id", m.ID, "error", err)
	}
}

// selectPromotable filters pins eligible for promotion: curate_runs >= rounds
// and not already promoted. Pure — it never mutates state or counters;
// promoting marks metadata, round-bumping stays curate's job.
func selectPromotable(pins []*store.Memory, rounds int) []*store.Memory {
	out := []*store.Memory{}
	for _, m := range pins {
		_, promoted, runs := pinPromotionMeta(m)
		if promoted || runs < rounds {
			continue
		}
		out = append(out, m)
	}
	return out
}

// metadataWriter is the subset of the store used for round-bumping; a concrete
// *store.MemoryStore satisfies it, and tests inject a failing writer to force
// UpdateMetadata failures.
type metadataWriter interface {
	UpdateMetadata(context.Context, string, map[string]any) error
}

// promoteTargetMetaKey is the metadata key storing a pin's promotion
// destination skill name; written by pin/amend --target, read by
// resolvePromoteTarget (single truth — no alternate key spelling).
const promoteTargetMetaKey = "promote_target"

// Constants for llmem promote.
const (
	// promoteMinRounds is the curate-run count a pin must reach before llmem
	// promote writes it into a skill file (matches curate's --auto-pin-rounds default).
	promoteMinRounds = 3
	// promoteTopicThreshold is the minimum tokenOverlap score between a pin's
	// text and a SKILL.md body for topic matching. Deliberately low because pin
	// text and skill prose overlap weakly; tuned once here, nowhere else.
	promoteTopicThreshold = 0.30
	// preferencesSkillName is the dedicated generated skill that llmem promote
	// owns and writes to when no better target matches.
	preferencesSkillName = "llmem-preferences"
	// promoteSectionMarker marks an auto-generated section inside a skill file;
	// the %s placeholder is filled with the section key (source skill name).
	promoteSectionMarker = "<!-- llmem auto-generated section: %s -->"
)

// resolveSkillsRoot returns the skills directory to promote into: the explicit
// skillsDir override, or ~/.agents/skills.
func resolveSkillsRoot(skillsDir string) (string, error) {
	if skillsDir != "" {
		return skillsDir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("llmem: promote: resolve home: %w", err)
	}
	return filepath.Join(home, ".agents", "skills"), nil
}

// promoteCmd writes promotion-eligible pinned rules into matching skill files:
// explicit target, matching installed skill, or the generated llmem-preferences skill.
func promoteCmd() *cobra.Command {
	var force string
	var skillsDir string
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "promote",
		Short: "Write promotion-eligible pinned rules into matching skill files",
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()
			ctx := context.Background()

			root, err := resolveSkillsRoot(skillsDir)
			if err != nil {
				return err
			}

			if dryRun {
				// Verification mode: resolve and print, write nothing — no skill
				// files, no metadata updates, no run records. Always exits 0.
				eligible, err := promotablePins(ctx, ms, promoteMinRounds)
				if err != nil {
					return fmt.Errorf("llmem: promote: candidates: %w", err)
				}
				for _, m := range eligible {
					_, skillName, ok := resolvePromoteTarget(*m, root, force)
					if !ok {
						fmt.Printf("dry-run: unresolved: %s\n", m.ID)
						continue
					}
					fmt.Printf("dry-run: %s -> %s\n", m.ID, skillName)
				}
				return nil
			}

			if force != "" && !validSkillTarget(force) {
				return fmt.Errorf("llmem: promote: invalid target: %s", force)
			}

			eligible, err := promotablePins(ctx, ms, promoteMinRounds)
			if err != nil {
				return fmt.Errorf("llmem: promote: candidates: %w", err)
			}
			if len(eligible) == 0 {
				fmt.Println("promote: nothing to promote")
				return nil
			}

			params := &store.RecordParams{Command: store.MaintenanceCommandPromote}
			return recordRun(ms, params, func() (store.MaintenanceRunCounts, store.MaintenanceOutcome, error) {
				counts := store.MaintenanceRunCounts{}

				if force != "" && (strings.ContainsAny(force, `/\`) || strings.Contains(force, "..")) {
					return counts, "", fmt.Errorf("llmem: promote: invalid target: %s", force)
				}

				eligible, err := promotablePins(ctx, ms, promoteMinRounds)
				if err != nil {
					return counts, "", fmt.Errorf("llmem: promote: candidates: %w", err)
				}
				if len(eligible) == 0 {
					fmt.Println("promote: nothing to promote")
					return counts, store.MaintenanceOutcomeSkippedEmpty, nil
				}
				counts.CandidatesChecked = len(eligible)

				targets := []store.RunTarget{}
				for _, m := range eligible {
					targetPath, skillName, ok := resolvePromoteTarget(*m, root, force)
					if !ok {
						// Only explicitly named targets can fail resolution; leave the
						// pin unmarked and report it (exit 0 — per-pin, not fatal).
						fmt.Printf("unresolved: %s\n", m.ID)
						counts.Failed++
						continue
					}
					heading := m.Source
					if heading == "" {
						heading = skillName
					}
					if err := writePromotedRule(targetPath, heading, m.Content); err != nil {
						return counts, "", err
					}
					if err := ms.UpdateMetadata(ctx, m.ID, map[string]any{"promoted": true}); err != nil {
						// The rule stays in the file; the next run is a no-op at the
						// write step (idempotent) and re-attempts marking.
						slog.Warn("llmem: promote: marking failed", "id", m.ID, "error", err)
						counts.Failed++
						continue
					}
					counts.Promoted++
					targets = append(targets, store.RunTarget{PinID: m.ID, SkillName: skillName, Section: heading})
					fmt.Printf("promoted: %s -> %s\n", m.ID, skillName)
				}
				params.Targets = targets
				return counts, store.MaintenanceOutcomeSuccess, nil
			})
		},
	}
	cmd.Flags().StringVar(&force, "target", "", "Write eligible pins into this skill directory name (no path separators)")
	cmd.Flags().StringVar(&skillsDir, "skills-dir", "", "Override the skills root directory (default: ~/.agents/skills)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print resolved targets without writing skill files, metadata, or run records")
	return cmd
}

// recordRun wraps run() (the existing RunE body), records one maintenance_runs
// row based on its result or error, and returns run's error unchanged.
// run() returns the outcome itself (store.MaintenanceOutcome) so each command
// derives skipped-empty at its own single decision point — the helper never
// re-derives it from counts. A non-nil error overrides the recorded outcome to
// store.MaintenanceOutcomeError with err.Error() in error_details.
// params carries the command name and targets (filled by the run closure for
// promote); failure to record is non-fatal — an audit write never breaks the
// audit subject.
func recordRun(ms *store.MemoryStore, params *store.RecordParams, run func() (store.MaintenanceRunCounts, store.MaintenanceOutcome, error)) error {
	counts, outcome, runErr := run()
	params.Counts = counts
	params.Outcome = outcome
	if runErr != nil {
		params.Outcome = store.MaintenanceOutcomeError
		params.ErrorDetails = runErr.Error()
	}
	if recErr := ms.RecordMaintenanceRun(context.Background(), *params); recErr != nil {
		slog.Warn(fmt.Sprintf("llmem: %s: run record failed", params.Command), "error", recErr)
	}
	return runErr
}

// promotablePins returns pinned stable memories eligible for promotion:
// metadata curate_runs >= rounds and promoted != true. It never mutates state;
// pins are selected without any bump. Returns an empty slice when no
// pin qualifies.
func promotablePins(ctx context.Context, ms *store.MemoryStore, rounds int) ([]*store.Memory, error) {
	pins, err := ms.ListPinned(ctx)
	if err != nil {
		return nil, err
	}
	return selectPromotable(pins, rounds), nil
}

// validSkillTarget reports whether s is a writable skill directory name:
// non-empty, no path separators ('/', '\\'), no "..". Mirrors the constraints
// enforced at promote time by resolvePromoteTarget.
func validSkillTarget(s string) bool {
	return s != "" && !strings.ContainsAny(s, `/\`) && !strings.Contains(s, "..")
}

// resolvePromoteTarget resolves a pin's target skill file under skillsRoot.
// Order: (1) forceTarget if non-empty → skillsRoot/<target>/SKILL.md;
// (2) pin metadata "promote_target" (string), same expansion;
// (3) topic-similarity scan of every skillsRoot/*/SKILL.md using tokenOverlap
// against the SKILL.md body — best score >= promoteTopicThreshold wins;
// (4) fallback skillsRoot/llmem-preferences/SKILL.md, created on demand.
// Steps (3) and (4) always resolve, so ok=false occurs ONLY when a target
// named by step (1) or (2) is invalid (contains path separators or "..", or
// fails paths.ValidateWritePath). The returned path is always under skillsRoot.
func resolvePromoteTarget(pin store.Memory, skillsRoot string, force string) (path, skillName string, ok bool) {
	named := force
	if named == "" {
		if v, present := pin.Metadata[promoteTargetMetaKey]; present {
			if s, isStr := v.(string); isStr {
				named = s
			}
		}
	}
	if named != "" {
		if !validSkillTarget(named) {
			return "", "", false
		}
		p := filepath.Join(skillsRoot, named, "SKILL.md")
		if _, err := paths.ValidateWritePath(p, "promote"); err != nil {
			return "", "", false
		}
		return p, named, true
	}

	best := ""
	bestScore := promoteTopicThreshold
	entries, err := os.ReadDir(skillsRoot)
	if err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			p := filepath.Join(skillsRoot, e.Name(), "SKILL.md")
			if _, err := paths.ValidateWritePath(p, "promote"); err != nil {
				continue
			}
			body, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			if score := tokenOverlap(pin.Content, string(body)); score > bestScore {
				bestScore = score
				best = e.Name()
			}
		}
	}
	if best != "" {
		return filepath.Join(skillsRoot, best, "SKILL.md"), best, true
	}

	p := filepath.Join(skillsRoot, preferencesSkillName, "SKILL.md")
	if _, err := paths.ValidateWritePath(p, "promote"); err != nil {
		return "", "", false
	}
	return p, preferencesSkillName, true
}

// writePromotedRule appends a rule to a skill file verbatim under an
// auto-generated section keyed by heading. Idempotent: if the rule text
// already exists in the file it makes no edit and returns no error; a new
// rule from an existing section is appended under that section rather than
// duplicating the heading. A missing file is created with a header noting it
// is maintained by llmem promote. Existing file content outside the appended
// block is never rewritten. IO errors are wrapped as llmem: promote: write.
func writePromotedRule(targetPath, heading, ruleText string) error {
	if err := os.MkdirAll(filepath.Dir(targetPath), 0700); err != nil {
		return fmt.Errorf("llmem: promote: write: %s: mkdir: %w", targetPath, err)
	}
	content := ""
	data, readErr := os.ReadFile(targetPath)
	if readErr != nil && !os.IsNotExist(readErr) {
		return fmt.Errorf("llmem: promote: write: %s: read: %w", targetPath, readErr)
	}
	content = string(data)
	if strings.Contains(content, ruleText) {
		return nil
	}
	sectionLine := fmt.Sprintf(promoteSectionMarker, heading)
	var out string
	if strings.Contains(content, sectionLine) {
		out = strings.Replace(content, sectionLine, sectionLine+"\n"+ruleText, 1)
	} else {
		var sb strings.Builder
		if content == "" {
			sb.WriteString("# Managed skill additions\n\nSections below are maintained by llmem promote. Do not edit them manually.\n")
		} else if !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		sb.WriteString(content)
		sb.WriteString("\n")
		sb.WriteString(sectionLine)
		sb.WriteString("\n")
		sb.WriteString(ruleText)
		sb.WriteString("\n")
		out = sb.String()
	}
	if err := os.WriteFile(targetPath, []byte(out), 0644); err != nil {
		return fmt.Errorf("llmem: promote: write: %s: %w", targetPath, err)
	}
	return nil
}

// tokenOverlap returns Jaccard similarity of word tokens (lowercased, punctuation-stripped).
func tokenOverlap(a, b string) float64 {
	setA := tokenize(a)
	setB := tokenize(b)
	if len(setA) == 0 || len(setB) == 0 {
		return 0
	}
	inter := 0
	for w := range setA {
		if setB[w] {
			inter++
		}
	}
	union := len(setA) + len(setB) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func tokenize(s string) map[string]bool {
	out := make(map[string]bool)
	for _, w := range strings.Fields(strings.ToLower(s)) {
		w = strings.Trim(w, ".,;:!?\"'()[]{}——-")
		if len(w) > 2 {
			out[w] = true
		}
	}
	return out
}

func migrateTypesCmd() *cobra.Command {
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "migrate-types",
		Short: "One-time migration from 7 legacy types to 3 new tier types",
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			result, err := ms.MigrateTypes(context.Background(), dryRun)
			if err != nil {
				return err
			}

			if dryRun {
				fmt.Println("Dry run — no changes made:")
			}
			fmt.Printf("Retyped:   %d\n", result.Retyped)
			fmt.Printf("Merged:    %d\n", result.Merged)
			fmt.Printf("Pruned:    %d\n", result.Pruned)
			fmt.Printf("Compressed: %d\n", result.Compressed)
			fmt.Printf("Extracted: %d\n", result.Extracted)
			return nil
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview changes without modifying the store")
	return cmd
}

func backfillEmbeddingsCmd() *cobra.Command {
	var (
		batchSize int
		dryRunVal bool
	)
	cmd := &cobra.Command{
		Use:   "backfill-embeddings",
		Short: "Generate embeddings for memories that lack them",
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := openStore()
			if err != nil {
				return err
			}
			defer ms.Close()

			embeddingEngine, err := embed.NewEmbeddingEngine(embed.EmbeddingConfig{})
			if err != nil {
				return fmt.Errorf("llmem: backfill-embeddings: failed to create embedding engine: %w", err)
			}

			availCtx, availCancel := context.WithTimeout(context.Background(), 5*time.Second)
			available := embeddingEngine.CheckAvailable(availCtx)
			availCancel()
			if !available {
				return fmt.Errorf("llmem: backfill-embeddings: Ollama embedding model not available (is Ollama running with nomic-embed-text?)")
			}

			memories, err := ms.Search(context.Background(), store.SearchParams{
				ValidOnly: true,
				Limit:     10000,
			})
			if err != nil {
				return err
			}

			var missing []*store.Memory
			for _, m := range memories {
				if len(m.Embedding) == 0 {
					missing = append(missing, m)
				}
			}

			if len(missing) == 0 {
				fmt.Println("All memories have embeddings. Nothing to backfill.")
				return nil
			}

			if dryRunVal {
				fmt.Printf("Would backfill %d memories with embeddings (dry run)\n", len(missing))
				return nil
			}

			backfilled := 0
			failed := 0
			for i, m := range missing {
				vec, embedErr := embeddingEngine.Embed(context.Background(), m.Content)
				if embedErr != nil {
					slog.Warn("llmem: backfill-embeddings: failed to embed", "id", m.ID, "error", embedErr)
					failed++
					continue
				}
				embBytes := store.VecToBytes(vec)
				_, updateErr := ms.Update(context.Background(), store.UpdateParams{
					ID:        m.ID,
					Embedding: embBytes,
				})
				if updateErr != nil {
					slog.Warn("llmem: backfill-embeddings: failed to update", "id", m.ID, "error", updateErr)
					failed++
					continue
				}
				backfilled++

				if batchSize > 0 && (i+1)%batchSize == 0 {
					fmt.Printf("Progress: %d/%d backfilled, %d failed\n", backfilled, len(missing), failed)
				}
			}

			fmt.Printf("Backfilled %d memories with embeddings (%d failed)\n", backfilled, failed)
			return nil
		},
	}
	cmd.Flags().IntVar(&batchSize, "batch-size", 50, "Print progress every N memories")
	cmd.Flags().BoolVar(&dryRunVal, "dry-run", false, "Count memories without embeddings without backfilling")
	return cmd
}

func defaultIfEmpty(val, defaultVal string) string {
	if val == "" {
		return defaultVal
	}
	return val
}
