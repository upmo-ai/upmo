package domain

import (
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// Schedule is the parsed form of a scheduled automation trigger.
// Its behavior is added with the scheduler implementation.
type Schedule struct {
	Spec     string
	Kind     string
	Location *time.Location
	Target   time.Time
	cron     cron.Schedule
}

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// ParseSchedule validates a cron or once trigger and resolves local wall time
// without inheriting cron's DST behavior.
func ParseSchedule(kind, spec, zone string) (Schedule, error) {
	zone, err := TimeZone(zone)
	if err != nil {
		return Schedule{}, ErrInput
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return Schedule{}, ErrInput
	}
	spec = strings.TrimSpace(spec)
	s := Schedule{Spec: spec, Kind: kind, Location: loc}
	switch kind {
	case KindCron:
		upper := strings.ToUpper(spec)
		if strings.HasPrefix(upper, "TZ=") || strings.HasPrefix(upper, "CRON_TZ=") || len(strings.Fields(spec)) != 5 {
			return Schedule{}, ErrInput
		}
		s.cron, err = cronParser.Parse(spec)
		if err != nil || !minimumInterval(s.cron) {
			return Schedule{}, ErrInput
		}
	case KindOnce:
		if strings.ContainsAny(spec, ".,") {
			return Schedule{}, ErrInput
		}
		if len(spec) == len("2006-01-02T15:04:05Z") || len(spec) == len("2006-01-02T15:04:05-07:00") {
			if parsed, parseErr := time.Parse(time.RFC3339, spec); parseErr == nil {
				s.Target = parsed.UTC()
				if year := s.Target.Year(); year < 1 || year > 9999 {
					return Schedule{}, ErrInput
				}
				return s, nil
			}
		}
		if len(spec) != len("2006-01-02T15:04") {
			return Schedule{}, ErrInput
		}
		wall, parseErr := time.Parse("2006-01-02T15:04", spec)
		if parseErr != nil {
			return Schedule{}, ErrInput
		}
		s.Target = resolveWall(wall, loc)
		if year := s.Target.UTC().Year(); year < 1 || year > 9999 {
			return Schedule{}, ErrInput
		}
	default:
		return Schedule{}, ErrInput
	}
	return s, nil
}

// minimumInterval checks nominal UTC calendar occurrences across a complete
// 28-year Gregorian weekday cycle, including its closing gap.
func minimumInterval(schedule cron.Schedule) bool {
	spec, ok := schedule.(*cron.SpecSchedule)
	if !ok {
		return false
	}
	timesOfDay := []int{}
	for h := 0; h < 24; h++ {
		if spec.Hour&(uint64(1)<<uint(h)) == 0 {
			continue
		}
		for m := 0; m < 60; m++ {
			if spec.Minute&(uint64(1)<<uint(m)) != 0 {
				timesOfDay = append(timesOfDay, h*60+m)
			}
		}
	}
	if len(timesOfDay) == 0 {
		return false
	}
	for i := 1; i < len(timesOfDay); i++ {
		if timesOfDay[i]-timesOfDay[i-1] < 15 {
			return false
		}
	}
	wrapGap := 1440 - timesOfDay[len(timesOfDay)-1] + timesOfDay[0]
	start := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(28, 0, 0)
	const starBit = uint64(1) << 63
	anyMatch := false
	firstDayMatch := false
	prevMatch := false
	hasAdjacentDays := false
	for d := start; d.Before(end); d = d.AddDate(0, 0, 1) {
		monthMatch := spec.Month&(uint64(1)<<uint(d.Month())) != 0
		domMatch := spec.Dom&(uint64(1)<<uint(d.Day())) != 0
		dowMatch := spec.Dow&(uint64(1)<<uint(d.Weekday())) != 0
		dayMatch := monthMatch && (domMatch && dowMatch)
		if spec.Dom&starBit == 0 && spec.Dow&starBit == 0 {
			dayMatch = monthMatch && (domMatch || dowMatch)
		}
		if d.Equal(start) {
			firstDayMatch = dayMatch
		}
		if dayMatch && prevMatch {
			hasAdjacentDays = true
		}
		anyMatch = anyMatch || dayMatch
		prevMatch = dayMatch
	}
	if prevMatch && firstDayMatch {
		hasAdjacentDays = true
	}
	if !anyMatch || hasAdjacentDays && wrapGap < 15 {
		return false
	}
	return true
}

// resolveWall chooses the first repeated instant and moves a nonexistent wall
// time to the first later transition instant.
func resolveWall(wall time.Time, loc *time.Location) time.Time {
	nominal := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), 0, 0, time.UTC)
	offsets, transitions := zoneOffsets(nominal, loc)
	var chosen time.Time
	for offset := range offsets {
		candidate := nominal.Add(-time.Duration(offset) * time.Second)
		local := candidate.In(loc)
		if local.Year() == wall.Year() && local.Month() == wall.Month() && local.Day() == wall.Day() && local.Hour() == wall.Hour() && local.Minute() == wall.Minute() {
			if chosen.IsZero() || candidate.Before(chosen) {
				chosen = candidate
			}
		}
	}
	if !chosen.IsZero() {
		return chosen
	}
	for _, at := range transitions {
		local := at.In(loc)
		if wallBefore(wall, local) {
			return at
		}
	}
	return time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), 0, 0, loc).UTC()
}

func zoneOffsets(nominal time.Time, loc *time.Location) (map[int]struct{}, []time.Time) {
	from, to := nominal.Add(-30*time.Hour), nominal.Add(30*time.Hour)
	offsets := map[int]struct{}{}
	transitions := []time.Time{}
	_, last := from.In(loc).Zone()
	offsets[last] = struct{}{}
	for at := from.Add(time.Hour); !at.After(to); at = at.Add(time.Hour) {
		_, offset := at.In(loc).Zone()
		offsets[offset] = struct{}{}
		if offset != last {
			lo, hi := at.Add(-time.Hour), at
			for hi.Sub(lo) > time.Second {
				mid := lo.Add(hi.Sub(lo) / 2).Truncate(time.Second)
				_, midOffset := mid.In(loc).Zone()
				if midOffset == last {
					lo = mid
				} else {
					hi = mid
				}
			}
			transitions = append(transitions, hi)
			last = offset
		}
	}
	return offsets, transitions
}

func wallBefore(wall, other time.Time) bool {
	return time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), 0, 0, time.UTC).
		Before(time.Date(other.Year(), other.Month(), other.Day(), other.Hour(), other.Minute(), 0, 0, time.UTC))
}

// Next returns a strictly later due instant.
func (s Schedule) Next(after time.Time) (time.Time, bool) {
	if s.Kind == KindOnce {
		return s.Target, s.Target.After(after)
	}
	wall := after.In(s.Location)
	virtual := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), wall.Nanosecond(), time.UTC)
	for i := 0; i < 366*3; i++ {
		virtual = s.cron.Next(virtual)
		if virtual.IsZero() {
			return time.Time{}, false
		}
		candidate := resolveWall(virtual, s.Location)
		if candidate.After(after) {
			return candidate, true
		}
	}
	return time.Time{}, false
}

// FirstDue returns the first cron instant at or after arming, and always
// returns a once target so past one-time fires can be recorded.
func (s Schedule) FirstDue(armedAt time.Time) (time.Time, bool) {
	if s.Kind == KindOnce {
		return s.Target, true
	}
	wall := armedAt.In(s.Location)
	virtual := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), 0, 0, time.UTC)
	if armedAt.Second() == 0 && armedAt.Nanosecond() == 0 {
		if candidate := resolveWall(virtual, s.Location); candidate.Equal(armedAt) && s.cron.Next(virtual.Add(-time.Nanosecond)).Equal(virtual) {
			return candidate, true
		}
	}
	return s.Next(armedAt)
}

func (s Schedule) NextAfter(due time.Time) (time.Time, bool) { return s.Next(due) }

// Words provides the stable human wording used by automation views.
func (s Schedule) Words() string {
	if s.Kind == KindOnce {
		return "Once on " + s.Target.In(s.Location).Format("2006-01-02 at 15:04 ") + s.Location.String()
	}
	parts := strings.Fields(s.Spec)
	if len(parts) == 5 {
		minute, hour, dom, month, dow := parts[0], parts[1], parts[2], parts[3], parts[4]
		if minute == "*/15" && hour == "*" && dom == "*" && month == "*" && dow == "*" {
			return "Every 15 minutes"
		}
		if minute == "0" && hour == "*" && dom == "*" && month == "*" && dow == "*" {
			return "Every hour"
		}
		if h, ok := clockPart(hour, 23); ok {
			if m, ok := clockPart(minute, 59); ok {
				when := two(h) + ":" + two(m)
				switch {
				case dom == "*" && month == "*" && dow == "*":
					return "Every day at " + when
				case dom == "*" && month == "*" && dow == "1-5":
					return "Every weekday at " + when
				case dom == "*" && month == "*" && dow == "1":
					return "Every Monday at " + when
				case dom == "1" && month == "*" && dow == "*":
					return "Monthly on day 1 at " + when
				}
			}
		}
	}
	return "Cron: " + s.Spec + " (" + s.Location.String() + ")"
}

func clockPart(value string, maximum int) (int, bool) {
	if value == "" {
		return 0, false
	}
	n := 0
	for _, r := range value {
		if r < '0' || r > '9' {
			return 0, false
		}
		n = n*10 + int(r-'0')
	}
	return n, n <= maximum
}

func two(value int) string {
	return fmt.Sprintf("%02d", value)
}
