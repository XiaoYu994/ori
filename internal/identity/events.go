package identity

// InvitationCreatedEvent 在新建组织成员邀请成功后触发（事务内事件）。
type InvitationCreatedEvent struct {
	Invitation Invitation
	Token      string
}

// TxEventName 返回领域事件标识。
func (InvitationCreatedEvent) TxEventName() string { return "invitation.created" }
