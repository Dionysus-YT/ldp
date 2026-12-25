package httpapi

import "ldp/internal/server/store"

func projectedTaskType(summary store.TaskSummary) string {
	if summary.TaskType != "" {
		return summary.TaskType
	}
	return "OBDUMPER_EXPORT"
}
