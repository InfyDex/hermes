package monitor

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

const mdstatFixture = `Personalities : [raid1] [raid6] [raid5] [raid4] [raid0] [raid10]
md0 : active raid1 sdb1[1] sda1[0]
      1953382464 blocks super 1.2 [2/2] [UU]
      bitmap: 0/15 pages [0KB], 65536KB chunk

md1 : active raid1 sdd1[1] sdc1[0](F)
      976630464 blocks super 1.2 [2/1] [_U]

md2 : active raid5 sdg1[2] sdf1[1]
      3906764800 blocks super 1.2 level 5, 512k chunk, algorithm 2 [3/2] [_UU]

md3 : active raid5 sdj1[3] sdi1[1] sdh1[0]
      3906764800 blocks super 1.2 level 5, 512k chunk, algorithm 2 [3/2] [UU_]
      [=>...................]  recovery =  8.1% (158900224/1953382400) finish=205.6min speed=145440K/sec

md4 : active (auto-read-only) raid1 sdl1[1] sdk1[0]
      976630464 blocks super 1.2 [2/2] [UU]
      	resync=PENDING

md5 : active raid10 sdp1[3] sdo1[2] sdn1[1] sdm1[0]
      1953260544 blocks super 1.2 512K chunks 2 near-copies [4/4] [UUUU]
      [==>..................]  check = 12.6% (247000000/1953260544) finish=150.2min speed=189000K/sec

md6 : active raid0 sdr1[1] sdq1[0]
      1953259520 blocks super 1.2 512k chunks

md7 : inactive sds1[0](S)
      976630464 blocks super 1.2

md8 : broken raid0 sdv1[1] sdu1[0]
      1953259520 blocks super 1.2 512k chunks

md127 : inactive sdu[1](S) sdt[0](S)
      5288 blocks super external:imsm

unused devices: <none>
`

func runMdstat(t *testing.T, content string) []Result {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mdstat")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	results, err := Mdstat{Path: path}.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return results
}

func TestMdstatLevels(t *testing.T) {
	got := map[string]Level{}
	for _, r := range runMdstat(t, mdstatFixture) {
		got[r.Key] = r.Level
	}
	want := map[string]Level{
		"mdstat:md0": OK,
		"mdstat:md1": Crit, // failed device
		"mdstat:md2": Crit, // degraded
		"mdstat:md3": Warn, // rebuilding
		"mdstat:md4": Warn, // resync pending
		"mdstat:md5": OK,   // scrub
		"mdstat:md6": OK,   // raid0 has no member status
		"mdstat:md7": Crit, // inactive
		"mdstat:md8": Crit, // lost member, no other marker
	}
	if len(got) != len(want) {
		t.Errorf("got %v", got)
	}
	for key, level := range want {
		if got[key] != level {
			t.Errorf("%s = %q, want %q", key, got[key], level)
		}
	}
}

func TestMdstatNothingToCheck(t *testing.T) {
	if r := runMdstat(t, "Personalities : \nunused devices: <none>\n"); len(r) != 0 {
		t.Errorf("no arrays = %+v", r)
	}
	missing := Mdstat{Path: filepath.Join(t.TempDir(), "none")}
	if r, err := missing.Run(context.Background()); err != nil || len(r) != 0 {
		t.Errorf("missing file = %+v, %v", r, err)
	}
	if _, err := (Mdstat{Path: t.TempDir()}).Run(context.Background()); err == nil {
		t.Error("unreadable path: no error")
	}
	if _, err := (Mdstat{}).Run(context.Background()); err != nil {
		t.Errorf("default path: %v", err)
	}
}
