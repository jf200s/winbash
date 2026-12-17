package shell

// OptionState 是持久会话的只读摘要,不包含 trap 脚本或变量内容。
type OptionState struct {
	Errexit  bool
	TrapExit bool
	TrapErr  bool
}

// OptionState 不执行脚本。与 Dir 一样,它不能和 Run 并发调用。
func (s *Session) OptionState() OptionState {
	var state OptionState
	state.Errexit, state.TrapExit, state.TrapErr = s.runner.CommandOptions()
	return state
}
