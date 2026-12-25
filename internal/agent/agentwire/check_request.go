package agentwire

// prepareCheckRequest 按检查协议原有顺序准备单次请求。成功时将同一份身份的清零责任移交给调用方。
func (s *StateStore) prepareCheckRequest(valid func() bool) (*identityState, *httpClient, string, error) {
	state, found, err := s.loadState()
	if err != nil {
		return nil, nil, "", err
	}
	if !found {
		return nil, nil, "", ErrIdentityUnavailable
	}
	handedOff := false
	defer func() {
		if !handedOff {
			state.destroy()
		}
	}()
	if state.pendingEnrollment() {
		return nil, nil, "", ErrEnrollmentPending
	}
	if !valid() {
		return nil, nil, "", ErrProtocolRejected
	}
	client, err := s.protocolClient(&state)
	if err != nil {
		return nil, nil, "", err
	}
	requestID, err := newOpaqueID()
	if err != nil {
		return nil, nil, "", ErrIdentityUnavailable
	}
	handedOff = true
	return &state, client, requestID, nil
}
