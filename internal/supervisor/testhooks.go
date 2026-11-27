package supervisor

func (m *Manager) IsSupervised(name string) bool {
	inst := m.Get(name)
	return inst != nil && m.hasSupervisor(inst)
}

func (inst *Instance) CurrentPid() int {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	if inst.proc == nil {
		return 0
	}
	return inst.proc.cmd.Process.Pid
}
