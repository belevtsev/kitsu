package cli

import (
	"context"
	"strings"
)

func uxFlagPresent(args []string, name string) bool {
	for _, arg := range args {
		if arg == "--" {
			break
		}
		key, _, _ := strings.Cut(arg, "=")
		if key == "--"+name || key == "-"+name {
			return true
		}
	}
	return false
}

func runUXUsageRecord(ctx context.Context, cfg Config, args []string) error {
	if !uxFlagPresent(args, "host") {
		return usagef("--host is required for host token notices; preferences do not select a protocol")
	}
	return runTokensRecord(ctx, cfg, args)
}
