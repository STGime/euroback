package functions

// Runners are the function runner endpoints. Free projects can run on a
// runner of their own (FUNCTION_RUNNER_URL_FREE: the functions-free pool,
// whose outbound traffic is limited to HTTP/HTTPS); every other project
// runs on the default runner. With no Free runner configured, every
// project runs on the default one.
type Runners struct {
	Default string // FUNCTION_RUNNER_URL
	Free    string // FUNCTION_RUNNER_URL_FREE; "" = Free projects use Default
}

// For returns the runner for a project on plan. Only the Free plan ("free",
// or no plan, which the runner treats as Free) goes to the Free runner;
// any other value, an unknown one included, stays on the default runner.
func (r Runners) For(plan string) string {
	if r.Free != "" && (plan == "" || plan == "free") {
		return r.Free
	}
	return r.Default
}
