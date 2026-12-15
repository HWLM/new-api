package authz

const ResourcePricingGroup = "pricing_group"

var (
	PricingGroupAuthorize = Permission{Resource: ResourcePricingGroup, Action: ActionPricingGroupAuthorize}
	PricingGroupWrite     = Permission{Resource: ResourcePricingGroup, Action: ActionPricingGroupWrite}
	PricingGroupMigrate   = Permission{Resource: ResourcePricingGroup, Action: ActionPricingGroupMigrate}
)

const (
	ActionPricingGroupAuthorize = "pricing_group_authorize"
	ActionPricingGroupWrite     = "pricing_group_write"
	ActionPricingGroupMigrate   = "pricing_group_migrate"
)

func init() {
	RegisterResource(ResourceDefinition{
		Resource: ResourcePricingGroup,
		LabelKey: "Pricing groups",
		Actions: []ActionDefinition{
			{
				Action:         ActionPricingGroupAuthorize,
				LabelKey:       "Authorize user pricing groups",
				DescriptionKey: "Grant or revoke the pricing groups and ratios a user can use.",
				DefaultRoles:   []string{BuiltInRoleAdmin},
			},
			{
				Action:         ActionPricingGroupWrite,
				LabelKey:       "Edit pricing groups",
				DescriptionKey: "Create or edit pricing groups: default ratio, channels, models and status.",
				DefaultRoles:   []string{BuiltInRoleAdmin},
			},
			{
				Action:         ActionPricingGroupMigrate,
				LabelKey:       "Run pricing migration",
				DescriptionKey: "Materialize legacy group authorizations into user-level pricing groups.",
				// 全量迁移高风险，默认只给 root；需要时按管理员单独授权。
				DefaultRoles: nil,
			},
		},
	})
}
