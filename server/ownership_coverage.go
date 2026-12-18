package main

import (
	"errors"
	"sort"
	"time"

	"github.com/kdlbs/kandev/pluginsdk"
)

func mergeOwnershipDayRanges(existing, incoming []pluginsdk.UsageOwnershipDayRangeV1) ([]pluginsdk.UsageOwnershipDayRangeV1, error) {
	if len(existing)+len(incoming) == 0 {
		return nil, nil
	}
	ranges := append(append([]pluginsdk.UsageOwnershipDayRangeV1(nil), existing...), incoming...)
	for _, dayRange := range ranges {
		if dayRange.SourceTimezone == "" {
			return nil, errors.New("daily ownership coverage is missing its source timezone")
		}
		start, startErr := time.Parse(time.DateOnly, dayRange.StartDay)
		end, endErr := time.Parse(time.DateOnly, dayRange.EndDay)
		if startErr != nil || endErr != nil || end.Before(start) {
			return nil, errors.New("daily ownership coverage has an invalid inclusive date range")
		}
		if _, err := time.LoadLocation(dayRange.SourceTimezone); err != nil {
			return nil, errors.New("daily ownership coverage has an unsupported source timezone")
		}
	}
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i].SourceTimezone != ranges[j].SourceTimezone {
			return ranges[i].SourceTimezone < ranges[j].SourceTimezone
		}
		if ranges[i].StartDay != ranges[j].StartDay {
			return ranges[i].StartDay < ranges[j].StartDay
		}
		return ranges[i].EndDay < ranges[j].EndDay
	})
	merged := make([]pluginsdk.UsageOwnershipDayRangeV1, 0, len(ranges))
	for _, dayRange := range ranges {
		if len(merged) == 0 || merged[len(merged)-1].SourceTimezone != dayRange.SourceTimezone {
			merged = append(merged, dayRange)
			continue
		}
		last := &merged[len(merged)-1]
		lastEnd, _ := time.Parse(time.DateOnly, last.EndDay)
		start, _ := time.Parse(time.DateOnly, dayRange.StartDay)
		if start.After(lastEnd.AddDate(0, 0, 1)) {
			merged = append(merged, dayRange)
			continue
		}
		if dayRange.EndDay > last.EndDay {
			last.EndDay = dayRange.EndDay
		}
	}
	if len(merged) > pluginsdk.UsageOwnershipMaxCoverageRangesPerSourceV1 {
		return nil, errors.New("daily ownership coverage exceeds the Host range limit")
	}
	return merged, nil
}
