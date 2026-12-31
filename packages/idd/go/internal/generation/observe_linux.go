package generation

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"idd/internal/statedir"
)

// ObservedClaim is display evidence, never an authorization or recovery input.
// Missing or stale locks are not evidence of a settled worker.
type ObservedClaim struct {
	Phase string
	Live  bool
	Since time.Time
}

type Claims map[string]ObservedClaim

func (c Claims) For(key string) ObservedClaim { return c[digest(key)] }

// ObserveClaims never takes, creates or changes an idd lock. The procfs
// snapshot may become stale immediately, so callers must also match durable
// job evidence to this specific claim before displaying an active worker.
func (d Deployment) ObserveClaims() (Claims, error) {
	if err := d.directory(); err != nil {
		return nil, err
	}
	l, err := statedir.OpenClaimed(d.dir())
	if err != nil {
		return nil, err
	}
	defer l.Close()
	prior, err := current(l)
	if err != nil {
		return nil, err
	}
	dir, err := os.Open(d.dir())
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(4097)
	if err != nil || len(entries) > 4096 {
		return nil, errClaim
	}
	locks, err := os.Open("/proc/locks")
	if err != nil {
		return nil, err
	}
	defer locks.Close()
	held := map[string]bool{}
	s := bufio.NewScanner(locks)
	for lines := 0; s.Scan(); lines++ {
		if lines > 32768 {
			return nil, errClaim
		}
		f := strings.Fields(s.Text())
		if len(f) == 8 && f[1] == "FLOCK" && f[2] == "ADVISORY" && f[3] == "WRITE" {
			held[f[5]] = true
		}
	}
	if s.Err() != nil {
		return nil, errClaim
	}
	result := Claims{}
	for _, entry := range entries {
		token, ok := strings.CutPrefix(entry.Name(), "claim-")
		if !ok {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil, errClaim
		}
		c, err := readClaim(l, token)
		after, statErr := os.Lstat(filepath.Join(d.dir(), entry.Name()))
		if err != nil || c.root != prior || statErr != nil || !os.SameFile(info, after) {
			return nil, errClaim
		}
		if c.phase == "settled" {
			continue
		}
		if !d.pinned(token, c.root) || result[c.key].Phase != "" {
			return nil, errClaim
		}
		v := ObservedClaim{Phase: c.phase, Since: info.ModTime()}
		if c.phase == "running" {
			worker, err := os.Lstat(filepath.Join(d.dir(), "worker-"+token))
			if err != nil || !worker.Mode().IsRegular() {
				return nil, errClaim
			}
			st := worker.Sys().(*syscall.Stat_t)
			dev := uint64(st.Dev)
			// Linux dev_t encoding (gnu_dev_major / gnu_dev_minor).
			major := (dev>>8)&0xfff | (dev>>32)&0xfffff000
			minor := dev&0xff | (dev>>12)&0xffffff00
			v.Live = held[fmt.Sprintf("%02x:%02x:%d", major, minor, st.Ino)]
		}
		result[c.key] = v
	}
	if end, err := current(l); err != nil || end != prior {
		return nil, errors.New("generation changed during observation")
	}
	return result, nil
}
