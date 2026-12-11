package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/open-octo/octo-agent/internal/app"
	"github.com/open-octo/octo-agent/internal/config"
	"github.com/open-octo/octo-agent/internal/tools"
)

// runDoctor is `octo doctor`: a read-only health check that works even when
// config.yml won't parse — the exact case that stops `octo` from starting. It
// checks the config file (parse + semantic Validate), runs a per-endpoint card
// (design §13.2: each channel's models + API key reachability), checks the
// Default/Lite references resolve, reports which web-search backend is live,
// prints ✓/✗ lines, and exits non-zero when anything is wrong so it can be
// scripted. It never mutates anything (`octo config --fix` does the repairs it
// points to).
func runDoctor(_ []string, _ io.Reader, stdout, stderr io.Writer) int {
	problems := 0
	note := func(ok bool, msg string) {
		mark := "✓"
		if !ok {
			mark = "✗"
			problems++
		}
		fmt.Fprintf(stdout, "  %s %s\n", mark, msg)
	}

	fmt.Fprintln(stdout, "octo doctor — checking your setup")
	fmt.Fprintln(stdout)

	path, perr := config.Path()
	if perr != nil {
		fmt.Fprintf(stderr, "  ✗ cannot resolve config path: %v\n", perr)
		return 1
	}
	fmt.Fprintf(stdout, "config: %s\n", path)

	cfg, err := config.Load()
	if err != nil {
		note(false, fmt.Sprintf("config.yml does not parse: %v", err))
		fmt.Fprintln(stdout)
		fmt.Fprintln(stdout, "  → run `octo config --fix` to restore the last good backup, or edit the file by hand.")
		fmt.Fprintf(stdout, "\n%d problem(s) found.\n", problems)
		return 1
	}
	if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
		fmt.Fprintln(stdout, "  ! config.yml not created yet — octo uses env vars + built-in defaults")
	} else {
		note(true, "config.yml parses")
	}
	for _, p := range cfg.Validate() {
		note(false, p)
	}
	fmt.Fprintf(stdout, "  ✓ %d endpoint(s) configured\n", len(cfg.Endpoints))

	// Per-endpoint cards (design §13.2): each endpoint's models + API key
	// reachability.
	if len(cfg.Endpoints) == 0 {
		fmt.Fprintln(stdout, "  ! no endpoints configured yet — run `octo config` to set one up")
	} else {
		fmt.Fprintln(stdout)
		fmt.Fprintln(stdout, "Endpoints:")
		for _, ep := range cfg.Endpoints {
			header := ep.ID
			if ep.Name != "" && ep.Name != ep.ID {
				header = fmt.Sprintf("%s (%s)", ep.ID, ep.Name)
			}
			info := ep.Provider
			if ep.BaseURL != "" {
				info += ", " + ep.BaseURL
			} else {
				info += " (provider default)"
			}
			// API key check: env var or endpoint.APIKey.
			keyOk, keyStatus := endpointKeyStatus(ep)
			mark := "✓"
			if !keyOk {
				mark = "✗"
				problems++
			}
			fmt.Fprintf(stdout, "  %s %s — %s\n", mark, header, info)
			// Models list (one line, comma-joined).
			var modelNames []string
			for _, m := range ep.Models {
				modelNames = append(modelNames, m.Model)
			}
			fmt.Fprintf(stdout, "      %d model(s): %s\n", len(ep.Models), strings.Join(modelNames, ", "))
			fmt.Fprintf(stdout, "      %s API key: %s\n", mark, keyStatus)
		}
	}

	// References section: Default + Lite must resolve to an endpoint+model.
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "References:")
	if cfg.Default == "" {
		if len(cfg.Endpoints) > 0 {
			note(true, "default = (unset, falls back to first endpoint's first model)")
		} else {
			fmt.Fprintln(stdout, "  · default = (unset, no endpoints)")
		}
	} else {
		if ep, m, ok := cfg.ResolveDefault(); ok {
			fmt.Fprintf(stdout, "  ✓ default = %s (resolves: %s::%s)\n", cfg.Default, ep.ID, m.Model)
		} else {
			note(false, fmt.Sprintf("default = %s (does not resolve)", cfg.Default))
		}
	}
	if cfg.Lite == "" {
		fmt.Fprintln(stdout, "  · lite = (none)")
	} else {
		// Lite resolves? Scan Endpoints for the composite id (resolveCompositeID
		// is unexported in package config — replicate the lookup here).
		liteEp, liteM, liteOK := resolveEndpointModel(cfg.Endpoints, cfg.Lite)
		if liteOK {
			if cfg.Lite == cfg.Default {
				note(false, fmt.Sprintf("lite = %s (equals default — should be cleared)", cfg.Lite))
			} else {
				fmt.Fprintf(stdout, "  ✓ lite = %s (resolves: %s::%s, ≠ default)\n", cfg.Lite, liteEp.ID, liteM.Model)
			}
		} else {
			note(false, fmt.Sprintf("lite = %s (does not resolve)", cfg.Lite))
		}
	}

	// Web search backend. Not a ✓/✗ check — the zero-key scraping path works,
	// it just returns markedly worse results, and users have no way of knowing
	// that two of the good backends have free tiers that cover ordinary use.
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Web search:")
	// The ✓ here is weaker than its neighbours on purpose — it proves the env
	// var is set, not that the key still works. A dead key falls through to
	// scraping on every search, and nothing short of spending a real query
	// would detect that, so the line names the var rather than claiming the
	// backend is live.
	if backend := tools.WebSearchKeyedBackend(); backend != "" {
		fmt.Fprintf(stdout, "  ✓ %s set — searches try %s first\n",
			tools.WebSearchKeyEnvVar(backend), backend)
	} else {
		fmt.Fprintln(stdout, "  ! no search key set — falling back to DuckDuckGo/Bing HTML scraping (poor results)")
		fmt.Fprintln(stdout, "    → set one of these for a real search index:")
		fmt.Fprintln(stdout, "        DEEPSEEK_API_KEY       $0.75/1000 searches        https://platform.deepseek.com/")
		fmt.Fprintln(stdout, "        BRAVE_SEARCH_API_KEY   1000 searches/month free   https://brave.com/search/api/")
		fmt.Fprintln(stdout, "        TAVILY_API_KEY         1000 searches/month free   https://www.tavily.com/")
		fmt.Fprintln(stdout, "        SERPER_API_KEY         2500 free, then $1/1000    https://serper.dev/")
		fmt.Fprintln(stdout, "        KEENABLE_API_KEY       100k/month free, $4/1000   https://keenable.ai/")
	}

	fmt.Fprintln(stdout)
	// Server-side search: only meaningful when at least one endpoint has the
	// flag set. A flag that is set but cannot take effect is the case worth
	// calling out.
	for _, ep := range cfg.Endpoints {
		if !ep.ServerWebSearch {
			continue
		}
		// Evaluate per model actually configured on this endpoint, so the report
		// names a model that is missing the capability instead of assuming
		// deepseek-flash is present.
		for _, m := range ep.Models {
			if config.ServerWebSearchEligible(ep.Provider, ep.BaseURL, ep.Protocol, m.Model) {
				fmt.Fprintf(stdout, "  ✓ endpoint %q model %q declares server-side search (deepseek_web_search)\n", ep.ID, m.Model)
			} else {
				fmt.Fprintf(stdout, "  ! endpoint %q model %q has server_web_search set but it will not take effect:\n", ep.ID, m.Model)
				if ep.Provider != "deepseek" {
					fmt.Fprintf(stdout, "      provider is %q, not deepseek\n", ep.Provider)
				}
				if ep.Protocol != "" && ep.Protocol != "openai" {
					fmt.Fprintf(stdout, "      protocol is %q, not openai\n", ep.Protocol)
				}
				if ep.BaseURL != "" && !strings.Contains(ep.BaseURL, "api.deepseek.com") {
					fmt.Fprintf(stdout, "      base_url %q is not the official DeepSeek host\n", ep.BaseURL)
				}
				if m.Model != "deepseek-flash" {
					fmt.Fprintf(stdout, "      model is %q, not deepseek-flash\n", m.Model)
				}
				fmt.Fprintf(stdout, "      → server-side search requires a deepseek endpoint on api.deepseek.com with model deepseek-flash\n")
			}
		}
	}

	if problems == 0 {
		fmt.Fprintln(stdout, "All checks passed.")
		return 0
	}
	fmt.Fprintf(stdout, "%d problem(s) found — `octo config --fix` can repair config issues.\n", problems)
	return 1
}

// resolveEndpointModel splits "<endpoint_id>::<model>" and finds the matching
// endpoint + model in the slice. Replicates config.Config.resolveCompositeID
// (unexported) for use in cmd/octo.
func resolveEndpointModel(endpoints []config.Endpoint, cid string) (config.Endpoint, config.EndpointModel, bool) {
	idx := strings.Index(cid, "::")
	if idx < 0 {
		return config.Endpoint{}, config.EndpointModel{}, false
	}
	epID := cid[:idx]
	modelName := cid[idx+2:]
	for _, ep := range endpoints {
		if ep.ID != epID {
			continue
		}
		for _, m := range ep.Models {
			if m.Model == modelName {
				return ep, m, true
			}
		}
	}
	return config.Endpoint{}, config.EndpointModel{}, false
}

// endpointKeyStatus reports whether a usable API key exists for the endpoint
// (env var or endpoint.APIKey), plus a human-readable status string. Mirrors
// the old apiKeyReachable/apiKeyStatus helpers but takes an Endpoint instead
// of a ModelEntry (PR5 deleted the flat Models path).
func endpointKeyStatus(ep config.Endpoint) (ok bool, status string) {
	envVar := app.VendorAPIKeyEnvVar(ep.Provider)
	if envVar == "" {
		envVar = strings.ToUpper(ep.Provider) + "_API_KEY"
	}
	if v := os.Getenv(envVar); v != "" {
		return true, "found via $" + envVar
	}
	if ep.APIKey != "" {
		return true, "found in endpoint.api_key"
	}
	if app.VendorKeyOptional(ep.Provider) {
		return true, "none (optional for a custom endpoint)"
	}
	return false, "missing (set $" + envVar + " or add api_key to the endpoint)"
}
