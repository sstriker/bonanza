package scheduler

// GetOperationAffinityKeyForTesting returns the affinity key of the
// task associated with an operation, so that tests can validate that
// affinity keys provided to Execute() are retained.
func (bq *InMemoryBuildQueue) GetOperationAffinityKeyForTesting(operationName string) []byte {
	bq.enter(bq.clock.Now())
	defer bq.leave()
	return bq.operationsNameMap[operationName].task.affinityKey
}
