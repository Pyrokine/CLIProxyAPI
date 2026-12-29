package usage

import (
	"time"

	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
)

func diagnosisFromFailure(record *coreusage.Record) *coreusage.RequestDiagnosis {
	failure := record.Fail
	summary := coreusage.FailureSummary{Category: failure.Category, StatusCode: failure.StatusCode}
	if summary.Category == "" {
		summary.Category = coreusage.FailureCategory(nil, summary.StatusCode)
	}
	if failure.Code == coreusage.FailureStreamTruncatedCode {
		summary.Category, summary.Stage = "missing_terminal", "stream"
	}
	if failure.StatusCode == 499 {
		summary.Category = "canceled"
	}
	at := record.RequestedAt.Add(record.Latency)
	if record.RequestedAt.IsZero() {
		at = time.Now()
	}
	summary.SetRetryAfter(failure.RetryAfter, at)
	return &coreusage.RequestDiagnosis{FailureSummary: summary}
}
