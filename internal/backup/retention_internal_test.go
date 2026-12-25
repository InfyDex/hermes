package backup

import (
	"reflect"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/models"
)

func TestForgetArgs(t *testing.T) {
	cases := []struct {
		name      string
		retention models.BackupRetention
		prune     bool
		want      []string
	}{
		{
			name:      "no policy keeps nothing",
			retention: models.BackupRetention{},
			prune:     true,
			want:      nil,
		},
		{
			name:      "negative counts are not a policy",
			retention: models.BackupRetention{KeepLast: -1, KeepDaily: -3},
			want:      nil,
		},
		{
			name:      "one bucket",
			retention: models.BackupRetention{KeepLast: 7},
			want:      []string{"forget", "--keep-last", "7"},
		},
		{
			name:      "a single yearly snapshot is a policy",
			retention: models.BackupRetention{KeepYearly: 1},
			want:      []string{"forget", "--keep-yearly", "1"},
		},
		{
			name:      "every bucket in restic's order",
			retention: models.BackupRetention{KeepLast: 7, KeepDaily: 14, KeepWeekly: 8, KeepMonthly: 12, KeepYearly: 3},
			want: []string{
				"forget",
				"--keep-last", "7",
				"--keep-daily", "14",
				"--keep-weekly", "8",
				"--keep-monthly", "12",
				"--keep-yearly", "3",
			},
		},
		{
			name:      "prune is appended after the last keep flag",
			retention: models.BackupRetention{KeepDaily: 30},
			prune:     true,
			want:      []string{"forget", "--keep-daily", "30", "--prune"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := forgetArgs(c.retention, c.prune)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("forgetArgs(%+v, %t) = %v, want %v", c.retention, c.prune, got, c.want)
			}
		})
	}
}
