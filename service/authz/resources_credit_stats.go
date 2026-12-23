package authz

const ResourceCreditStats = "credit_stats"

var (
	CreditStatsRead             = Permission{Resource: ResourceCreditStats, Action: ActionRead}
	CreditStatsConfirmationEdit = Permission{Resource: ResourceCreditStats, Action: ActionCreditStatsConfirmationEdit}
	CreditStatsRepaymentEdit    = Permission{Resource: ResourceCreditStats, Action: ActionRepaymentEdit}
)

const ActionRepaymentEdit = "repayment_edit"
const ActionCreditStatsConfirmationEdit = "credit_stats_confirmation_edit"

func init() {
	RegisterResource(ResourceDefinition{
		Resource: ResourceCreditStats,
		LabelKey: "Credit Statistics",
		Actions: []ActionDefinition{
			{
				Action:         ActionCreditStatsConfirmationEdit,
				LabelKey:       "Confirm credit history",
				DescriptionKey: "Freeze credit writes, confirm opening balances and enable credit rounds.",
				DefaultRoles:   nil,
			},
			{
				Action:         ActionRead,
				LabelKey:       "View credit statistics",
				DescriptionKey: "View recharge, gift, credit, repayment and outstanding figures on the credit statistics tab.",
				DefaultRoles:   []string{BuiltInRoleAdmin},
			},
			{
				Action:         ActionRepaymentEdit,
				LabelKey:       "Edit repayment records",
				DescriptionKey: "Record a new repayment or backfill historical credit/repayment entries.",
				DefaultRoles:   []string{BuiltInRoleAdmin},
			},
		},
	})
}
