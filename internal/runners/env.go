package runners

import (
	"strings"
)

// hermesSecretEnvNames lists the environment variables that hold hermes
// secrets (see internal/config/config.go). They are stripped from the
// environment handed to user jobs so that running `env` inside a job
// cannot write them into execution logs. Keep in sync with config.go.
var hermesSecretEnvNames = []string{
	"HERMES_SESSION_SECRET",
	"HERMES_BACKUP_KEY",
	"HERMES_PASSWORD",
	"HERMES_SMTP_PASS",
	"HERMES_DISCORD_WEBHOOK_URL",
}

// stripHermesSecrets returns env without the hermes secret variables,
// keeping every other entry.
func stripHermesSecrets(env []string) []string {
	drop := make(map[string]struct{}, len(hermesSecretEnvNames))
	for _, name := range hermesSecretEnvNames {
		drop[name] = struct{}{}
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if _, ok := drop[name]; ok {
			continue
		}
		out = append(out, kv)
	}
	return out
}
