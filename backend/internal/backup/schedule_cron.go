package backup

import (
	"strings"
	"time"
	_ "time/tzdata" // 最小运行镜像共用 Go 内嵌的 IANA 时区数据。

	"github.com/robfig/cron/v3"
)

const previewLimit = 5

type scheduleCalendar struct {
	spec cron.Schedule
	zone *time.Location
}

func parseScheduleCalendar(expression, timezone string) (scheduleCalendar, error) {
	fields := strings.Fields(expression)
	if len(fields) != 5 || len(expression) > 256 || strings.ContainsAny(expression, "=@") {
		return scheduleCalendar{}, errScheduleCron
	}
	for _, field := range fields {
		for entry := range strings.SplitSeq(field, ",") {
			if entry == "" {
				return scheduleCalendar{}, errScheduleCron
			}
		}
	}
	parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	spec, err := parser.Parse(expression)
	if err != nil {
		return scheduleCalendar{}, errScheduleCron
	}
	if timezone == "" || timezone == "Local" || len(timezone) > 128 {
		return scheduleCalendar{}, errScheduleTimezone
	}
	zone, err := time.LoadLocation(timezone)
	if err != nil {
		return scheduleCalendar{}, errScheduleTimezone
	}
	return scheduleCalendar{spec: spec, zone: zone}, nil
}

func scheduleWallTime(at time.Time) time.Time {
	_, offset := at.Zone()
	return at.UTC().Add(time.Duration(offset) * time.Second)
}

// firstInstant 在 IANA 时段内反查墙上时间。跳时没有对应时刻，回拨取最早匹配。
func (c scheduleCalendar) firstInstant(wall time.Time) time.Time {
	const offsetLimit = 24 * time.Hour
	limit := wall.Add(offsetLimit)
	for probe := wall.Add(-offsetLimit).In(c.zone); !probe.After(limit); {
		_, offset := probe.Zone()
		candidate := wall.Add(-time.Duration(offset) * time.Second).In(c.zone)
		_, end := probe.ZoneBounds()
		if !end.IsZero() && !end.After(probe) {
			// Go 的周期外推在闰年末可返回已到达的近似边界。
			end = time.Date(probe.UTC().Year()+1, 1, 1, 0, 0, 0, 0, time.UTC)
		}
		if !candidate.Before(probe) && (end.IsZero() || candidate.Before(end)) && scheduleWallTime(candidate).Equal(wall) {
			return candidate
		}
		if end.IsZero() {
			break
		}
		probe = end.In(c.zone)
	}
	return time.Time{}
}

// next 用 UTC 承载纯日历字段，再按 IANA 规则映射为实际时刻。
func (c scheduleCalendar) next(after, limit time.Time) time.Time {
	wallLimit := limit.UTC().Add(24 * time.Hour)
	for wall := c.spec.Next(scheduleWallTime(after.In(c.zone))); !wall.IsZero() && !wall.After(wallLimit); wall = c.spec.Next(wall) {
		at := c.firstInstant(wall)
		if !at.After(after) {
			continue
		}
		if !at.After(limit) {
			return at
		}
		break
	}
	return time.Time{}
}

func nextScheduleTimes(calendar scheduleCalendar, now time.Time, count int) []time.Time {
	times := make([]time.Time, 0, count)
	limit := now.UTC().AddDate(5, 0, 0)
	for len(times) < count {
		next := calendar.next(now, limit)
		if next.IsZero() {
			break
		}
		times = append(times, next)
		now = next
	}
	return times
}
