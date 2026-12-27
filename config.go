package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
)

type config struct {
	Listen   string `json:"listen"`
	Upstream string `json:"upstream"`
	// The only models the app may use. Nil is all that the server has.
	Models []string `json:"models"`
	// Set in every request, whatever the app sends there.
	Request      map[string]json.RawMessage `json:"request"`
	Instructions string                     `json:"instructions"`
	MaxRounds    int                        `json:"max_rounds"`
	ToolSeconds  int                        `json:"tool_seconds"`
	BudgetSecs   int                        `json:"budget_seconds"`
	MaxResult    int                        `json:"max_result_chars"`
	Servers      map[string]serverConfig    `json:"servers"`
}

type serverConfig struct {
	URL string `json:"url"`
	// The only tools the model gets from this server.
	Tools []string `json:"tools"`
	// A file with a bearer token for it.
	TokenFile string `json:"token_file"`
}

// A tool reaches the model as <server>_<tool>, and names that OpenAI's API
// takes have at most 64 of these characters.
var (
	serverName = regexp.MustCompile(`^[a-zA-Z0-9-]{1,32}$`)
	toolName   = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
)

func loadConfig(environ []string) (config, error) {
	path := ""
	for _, entry := range environ {
		if value, ok := strings.CutPrefix(entry, "GATEWAY_CONFIG="); ok {
			path = value
		}
	}
	if path == "" {
		return config{}, errors.New("GATEWAY_CONFIG must name the configuration file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return config{}, err
	}
	cfg, err := parseConfig(data)
	if err != nil {
		return config{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func parseConfig(data []byte) (config, error) {
	cfg := config{Listen: ":8080", MaxRounds: 6, ToolSeconds: 30, BudgetSecs: 120, MaxResult: 24_000}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return cfg, errors.New("more than one JSON value")
	}
	if _, _, err := net.SplitHostPort(cfg.Listen); err != nil {
		return cfg, fmt.Errorf("listen: %w", err)
	}
	if err := checkURL(cfg.Upstream); err != nil {
		return cfg, fmt.Errorf("upstream: %w", err)
	}
	cfg.Upstream = strings.TrimRight(cfg.Upstream, "/")
	// An empty list is more likely a mistake than a wish for all models.
	if cfg.Models != nil && len(cfg.Models) == 0 || slices.Contains(cfg.Models, "") {
		return cfg, errors.New("models must name the models the app may use")
	}
	for _, name := range []string{"model", "messages", "tools", "tool_choice", "parallel_tool_calls", "stream"} {
		if _, ok := cfg.Request[name]; ok {
			return cfg, fmt.Errorf("request: %s is the app's and the gateway's to set", name)
		}
	}
	for name, value := range map[string]int{
		"max_rounds": cfg.MaxRounds, "tool_seconds": cfg.ToolSeconds,
		"budget_seconds": cfg.BudgetSecs, "max_result_chars": cfg.MaxResult,
	} {
		if value < 1 {
			return cfg, fmt.Errorf("%s must be at least 1", name)
		}
	}
	for name, server := range cfg.Servers {
		if !serverName.MatchString(name) {
			return cfg, fmt.Errorf("servers: %q may only have letters, digits and dashes, at most 32", name)
		}
		if err := checkURL(server.URL); err != nil {
			return cfg, fmt.Errorf("servers.%s.url: %w", name, err)
		}
		if len(server.Tools) == 0 {
			return cfg, fmt.Errorf("servers.%s.tools must name the tools the model may use", name)
		}
		for _, tool := range server.Tools {
			if full := name + "_" + tool; !toolName.MatchString(full) {
				return cfg, fmt.Errorf("servers.%s.tools: %q cannot be a tool's name", name, full)
			}
		}
	}
	return cfg, nil
}

func checkURL(text string) error {
	parsed, err := url.Parse(text)
	if err != nil {
		return err
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("%q is not a plain http or https address", text)
	}
	return nil
}
