package supervisor

// recycled makes fp stand for a process that held its pid before: one with
// another start time.
func recycled(fp *foreignProcess) { fp.start += "0" }
