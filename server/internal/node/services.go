package node

func (ac *AgentConn) SetSecretRotationVersion(version int) {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	ac.secretRotationVersion = version
}

func (ac *AgentConn) SecretRotationVersion() int {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	return ac.secretRotationVersion
}

func (ac *AgentConn) SetServicesVersion(version int) {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	ac.servicesVersion = version
}

func (ac *AgentConn) ServicesVersion() int {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	return ac.servicesVersion
}
