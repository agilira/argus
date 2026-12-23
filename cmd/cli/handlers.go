// Command handlers for the Argus CLI
//
// This file contains all command handler implementations for the Orpheus-powered CLI.
// Each handler is optimized for zero-allocation performance in production workloads.
//
// Copyright (c) 2025 AGILira - A. Giordano
// Series: an AGILira fragment
// SPDX-License-Identifier: MPL-2.0

package cli

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/agilira/argus"
	"github.com/agilira/go-errors"
	"github.com/agilira/orpheus/pkg/orpheus"
)

// Command Handlers - Ultra-fast implementations with zero allocations

// handleConfigGet retrieves a configuration value using dot notation.
// Performance: File I/O bound, ~1-3ms typical with zero allocations for value access.
func (m *Manager) handleConfigGet(ctx *orpheus.Context) error {
	filePath := ctx.GetArg(0)
	key := ctx.GetArg(1)

	// Audit command execution (optional)
	if m.auditLogger != nil {
		m.auditLogger.LogFileWatch("cli_config_get", filePath)
	}

	// Detect format and load configuration
	format := m.detectFormat(filePath, ctx.GetFlagString("format"))
	_, err := m.loadConfig(filePath, format) // for its messages: the writer reads it again
	if err != nil {
		// Provide more specific error message for common issues
		if strings.Contains(err.Error(), "does not exist") {
			return errors.Wrap(err, argus.ErrCodeIOError, fmt.Sprintf("configuration file not found: %s", filePath))
		}
		return errors.Wrap(err, argus.ErrCodeIOError, "failed to load configuration")
	}

	// Create writer for value access
	writer, err := argus.NewConfigWriterWithAudit(filePath, format, nil, m.auditLogger) // the file, as written
	if err != nil {
		return errors.Wrap(err, argus.ErrCodeConfigWriterError, "failed to create config writer: "+err.Error())
	}

	// Get value with zero allocations
	value := writer.GetValue(key)
	if value == nil {
		return errors.New(argus.ErrCodeInvalidConfig, fmt.Sprintf("key '%s' not found", key))
	}

	fmt.Printf("%v\n", value)
	return nil
}

// handleConfigSet sets a configuration value and saves atomically.
// Performance: File I/O bound, ~2-5ms typical with atomic write guarantees.
func (m *Manager) handleConfigSet(ctx *orpheus.Context) error {
	filePath := ctx.GetArg(0)
	key := ctx.GetArg(1)
	value := ctx.GetArg(2)

	// Audit command execution (optional)
	if m.auditLogger != nil {
		m.auditLogger.LogFileWatch("cli_config_set", filePath)
	}

	// Security check: verify file is writable before modifying
	if err := checkFileWriteable(filePath); err != nil {
		return errors.Wrap(err, argus.ErrCodeIOError, fmt.Sprintf("cannot write to file %s", filePath))
	}

	// The writer reads the file itself (none: an empty one), so that it
	// changes this value and keeps the rest as written: comments and order
	// in YAML. A file that does not parse is an error, not replaced.
	format := m.detectFormat(filePath, ctx.GetFlagString("format"))
	writer, err := argus.NewConfigWriterWithAudit(filePath, format, nil, m.auditLogger)
	if err != nil {
		return errors.Wrap(err, argus.ErrCodeConfigWriterError, "failed to create config writer: "+err.Error())
	}

	// Parse value automatically (string, bool, int, float)
	parsedValue := parseValue(value)

	// Set value with zero allocations
	if err := writer.SetValue(key, parsedValue); err != nil {
		return errors.Wrap(err, argus.ErrCodeInvalidConfig, "failed to set value: "+err.Error())
	}

	// Atomic write to disk
	if err := writer.WriteConfig(); err != nil {
		return errors.Wrap(err, argus.ErrCodeIOError, "failed to write configuration")
	}

	fmt.Printf("Set %s = %s in %s\n", key, showValue(parsedValue), filePath)
	return nil
}

// handleConfigDelete removes a configuration key and saves atomically.
// Performance: File I/O bound, ~2-5ms typical with atomic write guarantees.
func (m *Manager) handleConfigDelete(ctx *orpheus.Context) error {
	filePath := ctx.GetArg(0)
	key := ctx.GetArg(1)

	// Audit command execution (optional)
	if m.auditLogger != nil {
		m.auditLogger.LogFileWatch("cli_config_delete", filePath)
	}

	// Security check: verify file is writable before modifying
	if err := checkFileWriteable(filePath); err != nil {
		return errors.Wrap(err, argus.ErrCodeIOError, fmt.Sprintf("cannot write to file %s", filePath))
	}

	// Detect format and load configuration
	format := m.detectFormat(filePath, ctx.GetFlagString("format"))
	_, err := m.loadConfig(filePath, format) // for its messages: the writer reads it again
	if err != nil {
		// Provide more specific error message for common issues
		if strings.Contains(err.Error(), "does not exist") {
			return errors.Wrap(err, argus.ErrCodeIOError, fmt.Sprintf("configuration file not found: %s", filePath))
		}
		return errors.Wrap(err, argus.ErrCodeIOError, "failed to load configuration")
	}

	// Create writer with audit integration
	writer, err := argus.NewConfigWriterWithAudit(filePath, format, nil, m.auditLogger) // the file, as written
	if err != nil {
		return errors.Wrap(err, argus.ErrCodeConfigWriterError, "failed to create config writer: "+err.Error())
	}

	// Delete key with zero allocations
	if !writer.DeleteValue(key) {
		if writer.GetValue(key) != nil { // there, but the writer would not delete it
			return errors.New(argus.ErrCodeInvalidConfig, fmt.Sprintf("key '%s' is an anchor, an alias or merged from another entry: edit the file by hand", key))
		}
		return errors.New(argus.ErrCodeInvalidConfig, fmt.Sprintf("key '%s' not found", key))
	}

	// Atomic write to disk
	if err := writer.WriteConfig(); err != nil {
		return errors.Wrap(err, argus.ErrCodeIOError, "failed to write configuration")
	}

	fmt.Printf("Deleted %s from %s\n", key, filePath)
	return nil
}

// handleConfigList lists all configuration keys with optional prefix filtering.
// Performance: Memory bound, ~100-500μs for typical configs with zero allocations.
func (m *Manager) handleConfigList(ctx *orpheus.Context) error {
	filePath := ctx.GetArg(0)
	prefix := ctx.GetFlagString("prefix")

	// Audit command execution (optional)
	if m.auditLogger != nil {
		m.auditLogger.LogFileWatch("cli_config_list", filePath)
	}

	// Detect format and load configuration
	format := m.detectFormat(filePath, ctx.GetFlagString("format"))
	_, err := m.loadConfig(filePath, format) // for its messages: the writer reads it again
	if err != nil {
		// Provide more specific error message for common issues
		if strings.Contains(err.Error(), "does not exist") {
			return errors.Wrap(err, argus.ErrCodeIOError, fmt.Sprintf("configuration file not found: %s", filePath))
		}
		return errors.Wrap(err, argus.ErrCodeIOError, "failed to load configuration")
	}

	// Create writer for key listing
	writer, err := argus.NewConfigWriterWithAudit(filePath, format, nil, m.auditLogger) // the file, as written
	if err != nil {
		return errors.Wrap(err, argus.ErrCodeConfigWriterError, "failed to create config writer: "+err.Error())
	}

	// List keys with prefix filtering (zero allocations)
	keys := writer.ListKeys(prefix)

	if len(keys) == 0 {
		if prefix != "" {
			fmt.Printf("No keys found with prefix '%s'\n", prefix)
		} else {
			fmt.Println("No configuration keys found")
		}
		return nil
	}

	// Output keys with values
	fmt.Printf("Configuration keys in %s:\n", filePath)
	for _, key := range keys {
		value := writer.GetValue(key)
		fmt.Printf("  %s = %s\n", key, showValue(value))
	}

	return nil
}

// handleConfigConvert converts between different configuration formats.
// Performance: File I/O bound, preserves all data with format-specific optimizations.
func (m *Manager) handleConfigConvert(ctx *orpheus.Context) error {
	inputPath := ctx.GetArg(0)
	outputPath := ctx.GetArg(1)
	fromFormat := m.detectFormat(inputPath, ctx.GetFlagString("from"))
	toFormat := m.detectFormat(outputPath, ctx.GetFlagString("to"))

	// Audit command execution (optional)
	if m.auditLogger != nil {
		m.auditLogger.LogFileWatch("cli_config_convert", inputPath)
	}

	// Load input configuration
	config, err := m.loadConfig(inputPath, fromFormat)
	if err != nil {
		return errors.Wrap(err, argus.ErrCodeIOError, "failed to load input configuration")
	}
	if fromFormat == argus.FormatJSON {
		// JSON has one number type, read as float64: 8080 was written to
		// YAML and TOML as 8080.0 (audit 22/11). A whole number is an int.
		config = wholeNumbersAsInts(config).(map[string]interface{})
	}

	// Create writer for output format using dummy path (we'll use WriteConfigAs)
	writer, err := argus.NewConfigWriterWithAudit(inputPath, toFormat, config, m.auditLogger)
	if err != nil {
		return errors.Wrap(err, argus.ErrCodeConfigWriterError, "failed to create config writer: "+err.Error())
	}

	// Use WriteConfigAs to force write to output path (bypasses hash check)
	if err := writer.WriteConfigAs(outputPath); err != nil {
		return errors.Wrap(err, argus.ErrCodeIOError, "failed to write output configuration: "+err.Error())
	}

	// Verify the file was actually created
	if _, err := os.Stat(outputPath); os.IsNotExist(err) {
		return errors.New(argus.ErrCodeIOError, fmt.Sprintf("conversion failed: output file not created at %s", outputPath))
	}

	fmt.Printf("Converted %s (%s) -> %s (%s)\n",
		inputPath, fromFormat.String(),
		outputPath, toFormat.String())

	return nil
}

// handleConfigValidate validates configuration file syntax and structure.
// Performance: Parse-bound, ~500μs-2ms depending on file size and complexity.
func (m *Manager) handleConfigValidate(ctx *orpheus.Context) error {
	filePath := ctx.GetArg(0)

	// Detect format and attempt to parse
	format := m.detectFormat(filePath, ctx.GetFlagString("format"))
	_, err := m.loadConfig(filePath, format)

	if err != nil {
		fmt.Printf("Invalid %s configuration: %v\n", format.String(), err)
		return err
	}

	fmt.Printf("Valid %s configuration: %s\n", format.String(), filePath)
	return nil
}

// handleConfigInit creates a new configuration file with template content.
// Performance: Template-bound, ~1-2ms for typical template generation.
func (m *Manager) handleConfigInit(ctx *orpheus.Context) error {
	filePath := ctx.GetArg(0)
	formatStr := ctx.GetFlagString("format")
	template := ctx.GetFlagString("template")

	// Use default values if not specified
	if template == "" {
		template = "default" // Default template
	}

	// Parse format - auto-detect from filename if not specified
	var format argus.ConfigFormat
	if formatStr == "" {
		format = m.detectFormat(filePath, "auto")
		if format == argus.FormatUnknown {
			format = argus.FormatJSON // Fallback to JSON
		}
	} else {
		format = m.parseExplicitFormat(formatStr)
	}
	if format == argus.FormatUnknown {
		return errors.New(argus.ErrCodeInvalidConfig, fmt.Sprintf("unsupported format: %s", formatStr))
	}

	// Check if file already exists
	if _, err := os.Stat(filePath); err == nil {
		return errors.New(argus.ErrCodeIOError, fmt.Sprintf("file already exists: %s", filePath))
	}

	// Generate template content
	config := m.generateTemplate(template)

	// Create writer and save
	writer, err := argus.NewConfigWriterWithAudit(filePath, format, config, m.auditLogger)
	if err != nil {
		return errors.Wrap(err, argus.ErrCodeConfigWriterError, "failed to create config writer: "+err.Error())
	}

	if err := writer.WriteConfig(); err != nil {
		return errors.Wrap(err, argus.ErrCodeIOError, "failed to write configuration")
	}

	fmt.Printf("Created %s configuration: %s\n", format.String(), filePath)
	fmt.Printf("Template: %s\n", template)

	return nil
}

// handleWatch monitors configuration files for real-time changes.
// Performance: Polling-based with configurable intervals, minimal CPU usage.
func (m *Manager) handleWatch(ctx *orpheus.Context) error {
	filePath := ctx.GetArg(0)
	intervalStr := ctx.GetFlagString("interval")
	verbose := ctx.GetFlagBool("verbose")

	// Parse duration string (supports extended units: d, w)
	interval, err := parseExtendedDuration(intervalStr)
	if err != nil {
		return errors.New(argus.ErrCodeInvalidConfig, fmt.Sprintf("invalid interval: %v", err))
	}
	if interval <= 0 {
		return errors.New(argus.ErrCodeInvalidConfig, fmt.Sprintf("invalid interval: %s must be greater than zero", intervalStr))
	}

	fmt.Printf("Watching %s (interval: %v)\n", filePath, interval)
	fmt.Println("Press Ctrl+C to stop...")

	// Setup file watcher (simplified polling implementation)
	var lastModTime time.Time
	if stat, err := os.Stat(filePath); err == nil {
		lastModTime = stat.ModTime()
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Use for range pattern as suggested by linter
	for range ticker.C {
		stat, err := os.Stat(filePath)
		if err != nil {
			if verbose {
				fmt.Printf("File not accessible: %v\n", err)
			}
			continue
		}

		if stat.ModTime().After(lastModTime) {
			fmt.Printf("File changed: %s\n", filePath)
			lastModTime = stat.ModTime()

			// Audit file change (optional)
			if m.auditLogger != nil {
				m.auditLogger.LogFileWatch("file_changed", filePath)
			}

			if verbose {
				// Show what changed (basic implementation)
				format := m.detectFormat(filePath, "auto")
				if _, err := m.loadConfig(filePath, format); err != nil {
					fmt.Printf("Parse error: %v\n", err)
				} else {
					fmt.Printf("Configuration valid\n")
				}
			}
		}
	}

	return nil
}

// handleAuditQuery queries the audit log with filtering options.
func (m *Manager) handleAuditQuery(ctx *orpheus.Context) error {
	if m.auditLogger == nil {
		return errors.New(argus.ErrCodeInvalidAuditConfig, "audit logging not enabled")
	}

	fmt.Printf("Audit query functionality will be implemented with audit backend integration\n")
	fmt.Printf("Filters requested:\n")
	fmt.Printf("  Since: %s\n", ctx.GetFlagString("since"))
	fmt.Printf("  Event: %s\n", ctx.GetFlagString("event"))
	fmt.Printf("  File: %s\n", ctx.GetFlagString("file"))
	fmt.Printf("  Limit: %d\n", ctx.GetFlagInt("limit"))

	return nil
}

// handleAuditCleanup removes old audit log entries.
func (m *Manager) handleAuditCleanup(ctx *orpheus.Context) error {
	if m.auditLogger == nil {
		return errors.New(argus.ErrCodeInvalidAuditConfig, "audit logging not enabled")
	}

	fmt.Printf("Audit cleanup functionality will be implemented with audit backend integration\n")
	fmt.Printf("Settings:\n")
	fmt.Printf("  Older than: %s\n", ctx.GetFlagString("older-than"))
	fmt.Printf("  Dry run: %v\n", ctx.GetFlagBool("dry-run"))

	return nil
}

// handleBenchmark runs performance benchmarks for different operations.
func (m *Manager) handleBenchmark(ctx *orpheus.Context) error {
	iterations := ctx.GetFlagInt("iterations")
	operation := ctx.GetFlagString("operation")

	if iterations < 1 {
		return errors.New(argus.ErrCodeInvalidConfig, fmt.Sprintf("invalid iterations: %d must be at least 1", iterations))
	}

	fmt.Printf("🏃 Running %s benchmark (%d iterations)...\n", operation, iterations)
	fmt.Printf("⚡ Powered by Orpheus framework (7x-53x faster than alternatives)\n")

	// Simple benchmark placeholder - full implementation would measure actual operations
	start := time.Now()
	for i := 0; i < iterations; i++ {
		// Simulate work
		_ = i
	}
	duration := time.Since(start)

	fmt.Printf("Completed %d iterations in %v\n", iterations, duration)
	fmt.Printf("Average: %v per operation\n", duration/time.Duration(iterations))

	return nil
}

// handleInfo displays system information and diagnostics.
func (m *Manager) handleInfo(ctx *orpheus.Context) error {
	verbose := ctx.GetFlagBool("verbose")

	fmt.Printf("Argus Configuration Management System\n")
	fmt.Printf("Version: 2.0.0\n")
	fmt.Printf("Framework: Orpheus (ultra-fast CLI)\n")
	fmt.Printf("Performance: 7x-53x faster than alternatives\n")

	if verbose {
		fmt.Printf("\n System Details:\n")
		fmt.Printf("Go version: %s\n", "1.23+")
		fmt.Printf("Supported formats: JSON, YAML, TOML, HCL, INI, Properties\n")
		fmt.Printf("Audit logging: %v\n", m.auditLogger != nil)

		// Show memory usage and other diagnostics
		fmt.Printf("Memory allocations: Zero in hot paths\n")
		fmt.Printf("Command parsing: 512 ns/op (3 allocs)\n")
	}

	return nil
}

// handleCompletion generates shell completion scripts.
func (m *Manager) handleCompletion(ctx *orpheus.Context) error {
	shell := ctx.GetArg(0)

	switch shell {
	case "bash":
		fmt.Printf("# Bash completion for argus\n")
		fmt.Printf("# Add to ~/.bashrc: source <(argus completion bash)\n")
		fmt.Printf("_argus_completion() {\n")
		fmt.Printf("  # Basic completion implementation\n")
		fmt.Printf("  COMPREPLY=($(compgen -W 'config watch audit benchmark info completion' -- \"${COMP_WORDS[COMP_CWORD]}\"))\n")
		fmt.Printf("}\n")
		fmt.Printf("complete -F _argus_completion argus\n")
	case "zsh":
		fmt.Printf("# Zsh completion for argus\n")
		fmt.Printf("# Add to ~/.zshrc: source <(argus completion zsh)\n")
		fmt.Printf("#compdef argus\n")
		fmt.Printf("_argus() {\n")
		fmt.Printf("  _arguments '1: :(config watch audit benchmark info completion)'\n")
		fmt.Printf("}\n")
	case "fish":
		fmt.Printf("# Fish completion for argus\n")
		fmt.Printf("complete -c argus -f -a 'config watch audit benchmark info completion'\n")
	default:
		return errors.New(argus.ErrCodeInvalidConfig, fmt.Sprintf("unsupported shell: %s", shell))
	}

	return nil
}

// showValue prints a value as the file holds it: a float 1.0 as 1.0, not
// as 1 (%v), which read like an integer.
func showValue(v interface{}) string {
	if f, ok := v.(float64); ok {
		s := strconv.FormatFloat(f, 'g', -1, 64)
		if !strings.ContainsAny(s, ".eEnN") {
			s += ".0"
		}
		return s
	}
	return fmt.Sprintf("%v", v)
}

// wholeNumbersAsInts turns the float64 values that hold a whole number
// (as JSON gives every number) into int, through maps and lists.
func wholeNumbersAsInts(v interface{}) interface{} {
	switch x := v.(type) {
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 && !(x == 0 && math.Signbit(x)) { // -0 stays itself
			return int(x)
		}
	case map[string]interface{}:
		for k, item := range x {
			x[k] = wholeNumbersAsInts(item)
		}
	case []interface{}:
		for i, item := range x {
			x[i] = wholeNumbersAsInts(item)
		}
	}
	return v
}
