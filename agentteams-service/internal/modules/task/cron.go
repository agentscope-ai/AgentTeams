package task

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// CronSpec is a parsed five-field cron expression (minute hour dom month
// dow). Fields are bitsets over their value range. It supports "*", "a",
// "a-b", "*/n", "a-b/n" and comma lists; names are not supported. Each match
// starts a UTC occurrence window.
//
// dom/dow follow the Vixie convention: when both are restricted, a day
// matches if either field matches.
type CronSpec struct {
	minute uint64
	hour   uint64
	dom    uint64
	month  uint64
	dow    uint64
	// domRestricted/dowRestricted record whether the field allows every
	// value, needed for the dom/dow OR rule.
	domRestricted bool
	dowRestricted bool
}

const cronYearsLookahead = 5

// ParseCron parses a five-field cron expression.
func ParseCron(expr string) (*CronSpec, error) {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron: want 5 fields, got %d", len(fields))
	}
	spec := &CronSpec{}
	var err error
	if spec.minute, err = parseCronField(fields[0], 0, 59); err != nil {
		return nil, fmt.Errorf("cron minute: %w", err)
	}
	if spec.hour, err = parseCronField(fields[1], 0, 23); err != nil {
		return nil, fmt.Errorf("cron hour: %w", err)
	}
	if spec.dom, err = parseCronField(fields[2], 1, 31); err != nil {
		return nil, fmt.Errorf("cron dom: %w", err)
	}
	if spec.month, err = parseCronField(fields[3], 1, 12); err != nil {
		return nil, fmt.Errorf("cron month: %w", err)
	}
	if spec.dow, err = parseCronField(fields[4], 0, 6); err != nil {
		return nil, fmt.Errorf("cron dow: %w", err)
	}
	spec.domRestricted = !strings.HasPrefix(fields[2], "*")
	spec.dowRestricted = !strings.HasPrefix(fields[4], "*")
	return spec, nil
}

func parseCronField(field string, lo, hi int) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return 0, fmt.Errorf("empty value")
		}
		step := 1
		if i := strings.Index(part, "/"); i >= 0 {
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 {
				return 0, fmt.Errorf("bad step %q", part[i+1:])
			}
			step = n
			part = part[:i]
		}
		base, end := lo, hi
		if part != "*" {
			if i := strings.Index(part, "-"); i >= 0 {
				a, err := strconv.Atoi(part[:i])
				if err != nil {
					return 0, fmt.Errorf("bad range start %q", part[:i])
				}
				b, err := strconv.Atoi(part[i+1:])
				if err != nil {
					return 0, fmt.Errorf("bad range end %q", part[i+1:])
				}
				if a < lo || b > hi || a > b {
					return 0, fmt.Errorf("range %d-%d outside %d..%d", a, b, lo, hi)
				}
				base, end = a, b
			} else {
				v, err := strconv.Atoi(part)
				if err != nil {
					return 0, fmt.Errorf("bad value %q", part)
				}
				if v < lo || v > hi {
					return 0, fmt.Errorf("value %d outside %d..%d", v, lo, hi)
				}
				base, end = v, v
			}
		}
		for v := base; v <= end; v += step {
			bits |= 1 << uint(v)
		}
	}
	if bits == 0 {
		return 0, fmt.Errorf("no values")
	}
	return bits, nil
}

func bitSet(bits uint64, v int) bool { return bits&(1<<uint(v)) != 0 }

// matches reports whether the minute t matches the expression.
func (c *CronSpec) matches(t time.Time) bool {
	if !bitSet(c.month, int(t.Month())) || !bitSet(c.hour, t.Hour()) || !bitSet(c.minute, t.Minute()) {
		return false
	}
	dom := bitSet(c.dom, t.Day())
	dow := bitSet(c.dow, int(t.Weekday()))
	if c.domRestricted && c.dowRestricted {
		return dom || dow
	}
	return dom && dow
}

// Next returns the first match strictly after t (UTC).
func (c *CronSpec) Next(t time.Time) (time.Time, bool) {
	t = t.UTC().Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(cronYearsLookahead, 0, 0)
	for t.Before(limit) {
		if c.matches(t) {
			return t, true
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}, false
}

// DueBetween returns the occurrence windows in (after, now], at most cap
// entries. It is used by the scheduler with now = current tick time.
func (c *CronSpec) DueBetween(after, now time.Time, cap int) []time.Time {
	if cap <= 0 {
		cap = 1000
	}
	var out []time.Time
	next, ok := c.Next(after)
	for ok && !next.After(now) {
		out = append(out, next)
		if len(out) >= cap {
			break
		}
		next, ok = c.Next(next)
	}
	return out
}
