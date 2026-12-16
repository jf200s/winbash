package interp

// CommandOptions reports errexit and the presence of nonempty EXIT and ERR
// callbacks, never their contents. Like Run, it requires exclusive access to r.
// Running a probe script instead would itself trigger EXIT (winbash #6).
func (r *Runner) CommandOptions() (errexit, trapExit, trapErr bool) {
	return r.opts[optErrExit], r.callbackExit != "", r.callbackErr != ""
}
