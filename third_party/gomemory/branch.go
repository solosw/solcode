package memory

// BranchStatus describes execution, not transaction commit or rollback.
type BranchStatus string

const (
	BranchSucceeded BranchStatus = "succeeded"
	BranchFailed    BranchStatus = "failed"
	BranchPartial   BranchStatus = "partial"
	BranchSkipped   BranchStatus = "skipped"
)

// BranchResult is an execution tree. Count is the child result count before
// parent deduplication/limiting. Counts across ancestors must not be summed.
// Err remains available even when an optional failure or successful fallback
// suppresses the top-level error. Partial write results have not been rolled back.
type BranchResult struct {
	Name     string
	Required bool
	Status   BranchStatus
	Count    int
	Err      error
	Reason   string
	Children []BranchResult
}

func ReportBranch(name string, required bool, count int, err error, children []BranchResult) BranchResult {
	status := BranchSucceeded
	if err != nil {
		status = BranchFailed
		if count > 0 {
			status = BranchPartial
		}
	}
	return BranchResult{Name: name, Required: required, Status: status, Count: count, Err: err, Children: children}
}
