// Package agentstate 定义 Agent 使用的固定预检查绑定。
package agentstate

// PrecheckBinding 是控制面冻结的标识及版本事实，用于复验当前 Agent 领取的预检查。
type PrecheckBinding struct {
	PrecheckID         string
	NodeID             string
	DraftRevision      int64
	ConfigFingerprint  string
	CredentialRevision int64
	NodeFactsVersion   int64
}
