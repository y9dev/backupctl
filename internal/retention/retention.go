package retention

import (
	"fmt"
	"log/slog"
	"os"
	"sort"
	"time"

	"backupctl/internal/database"
	"backupctl/internal/models"
)

type Rule struct {
	Count  int
	Window time.Duration
}

type Policy struct {
	Hourly  Rule
	Daily   Rule
	Weekly  Rule
	Monthly Rule
}

type Result struct {
	Kept    []models.Backup
	Deleted []models.Backup
}

// NowFunc returns the current time for retention decisions.
// Overridden in tests to freeze/drive time deterministically.
var NowFunc = func() time.Time { return time.Now().UTC() }

// Select determines protected backups (GFS rotation). Backups are examined
// newest-first and all times are UTC.
//
//   - Hourly:  Count newest backups within Window.
//   - Daily:   newest backup of each of the last Count calendar days that
//     have backups, within Window.
//   - Weekly:  newest backup of each of the last Count ISO weeks that have
//     backups, within Window.
//   - Monthly: newest backup of each of the last Count calendar months that
//     have backups, within Window.
//
// A bucket already represented by a backup kept by an earlier tier (for
// example today, covered by the hourly tier) still counts toward Count, so
// "daily: 14" means the last 14 days, not 14 extra copies. The union of all
// tiers is kept. Since retention runs after every backup and deletes for good,
// a bucket that is not protected on a given run is lost forever, which is why
// each bucket must be claimed by its newest backup.
func Select(backups []models.Backup, p Policy, now time.Time) (keep map[int64]bool) {
	keep = map[int64]bool{}
	if len(backups) == 0 {
		return keep
	}
	sorted := append([]models.Backup(nil), backups...)
	// Newest-first; ID desc breaks CreatedAt ties deterministically
	// (sort.Slice alone is unstable for equal timestamps).
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].CreatedAt.Equal(sorted[j].CreatedAt) {
			return sorted[i].ID > sorted[j].ID
		}
		return sorted[i].CreatedAt.After(sorted[j].CreatedAt)
	})

	inWindow := func(b models.Backup, window time.Duration) bool {
		return now.Sub(b.CreatedAt) <= window
	}

	// Tier 1: N newest within window.
	if p.Hourly.Count > 0 {
		n := 0
		for _, b := range sorted {
			if n >= p.Hourly.Count {
				break
			}
			if inWindow(b, p.Hourly.Window) {
				keep[b.ID] = true
				n++
			}
		}
	}

	dayKey := func(b models.Backup) string { return b.CreatedAt.UTC().Format("2006-01-02") }
	weekKey := func(b models.Backup) string {
		y, w := b.CreatedAt.UTC().ISOWeek()
		return fmt.Sprintf("%d-W%02d", y, w)
	}
	monthKey := func(b models.Backup) string { return b.CreatedAt.UTC().Format("2006-01") }

	// Tiers 2-4: the newest backup of each time bucket. Buckets already
	// represented by a kept backup count toward the quota.
	perBucket := func(r Rule, key func(models.Backup) string) {
		if r.Count <= 0 {
			return
		}
		seen := map[string]bool{}
		for _, b := range sorted {
			if !inWindow(b, r.Window) {
				continue
			}
			k := key(b)
			if seen[k] {
				continue
			}
			seen[k] = true
			keep[b.ID] = true
			if len(seen) >= r.Count {
				break
			}
		}
	}
	perBucket(p.Daily, dayKey)
	perBucket(p.Weekly, weekKey)
	perBucket(p.Monthly, monthKey)

	// Never delete everything: always keep the newest one.
	if len(keep) == 0 {
		keep[sorted[0].ID] = true
	}
	return keep
}

// Run applies retention for a job: deletes unprotected files, updates DB.
// Time source is NowFunc (mockable in tests). Prefer RunAt for explicit time.
func Run(db *database.DB, jobID int64, p Policy, log *slog.Logger) (Result, error) {
	return RunAt(db, jobID, p, NowFunc(), log)
}

// RunAt is Run with explicit now (deterministic rotation under time mocks).
func RunAt(db *database.DB, jobID int64, p Policy, now time.Time, log *slog.Logger) (Result, error) {
	var res Result
	backups, err := db.ListBackups(jobID, 0)
	if err != nil {
		return res, err
	}
	keep := Select(backups, p, now)
	for _, b := range backups {
		if keep[b.ID] {
			res.Kept = append(res.Kept, b)
			continue
		}
		// safe deletion: remove file first
		if err := os.Remove(b.Path); err != nil && !os.IsNotExist(err) {
			if log != nil {
				log.Warn("retention remove failed", "path", b.Path, "error", err)
			}
			// do not delete DB record
			res.Kept = append(res.Kept, b)
			continue
		}
		if err := db.DeleteBackup(b.ID); err != nil {
			if log != nil {
				log.Warn("retention db delete failed", "id", b.ID, "error", err)
			}
			res.Kept = append(res.Kept, b)
			continue
		}
		res.Deleted = append(res.Deleted, b)
	}
	if log != nil {
		log.Info("retention completed", "job_id", jobID, "kept", len(res.Kept), "deleted", len(res.Deleted))
	}
	return res, nil
}
