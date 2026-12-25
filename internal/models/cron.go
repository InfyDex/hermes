package models

import (
	"errors"
	"strings"

	"github.com/robfig/cron/v3"
)

// CronParser accepts six-field expressions with seconds first, plus
// the human-readable descriptors. It lives in models so the database
// store and the scheduler share one parser without an import cycle.
var CronParser = cron.NewParser(cron.Second | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// ValidateCron reports whether expr is a valid schedule expression.
func ValidateCron(expr string) error {
	if (strings.HasPrefix(expr, "TZ=") || strings.HasPrefix(expr, "CRON_TZ=")) && !strings.Contains(expr, " ") {
		return errors.New("invalid timezone prefix: expected \"TZ=<zone> <spec>\"")
	}
	_, err := CronParser.Parse(expr)
	return err
}
