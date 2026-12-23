package router

import (
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/service/authz"

	// Import oauth package to register providers via init()
	_ "github.com/QuantumNous/new-api/oauth"

	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
)

func SetApiRouter(router *gin.Engine) {
	apiRouter := router.Group("/api")
	apiRouter.Use(middleware.RouteTag("api"))
	apiRouter.Use(gzip.Gzip(gzip.DefaultCompression))
	apiRouter.Use(middleware.BodyStorageCleanup()) // 清理请求体存储
	apiRouter.Use(middleware.GlobalAPIRateLimit())
	anonymousRequestBodyLimit := middleware.AnonymousRequestBodyLimit()
	{
		apiRouter.GET("/setup", controller.GetSetup)
		apiRouter.POST("/setup", anonymousRequestBodyLimit, controller.PostSetup)
		apiRouter.GET("/status", controller.GetStatus)
		apiRouter.GET("/uptime/status", controller.GetUptimeKumaStatus)
		apiRouter.GET("/models", middleware.UserAuth(), controller.DashboardListModels)
		apiRouter.GET("/status/test", middleware.AdminAuth(), controller.TestStatus)
		apiRouter.GET("/notice", controller.GetNotice)
		apiRouter.GET("/user-agreement", controller.GetUserAgreement)
		apiRouter.GET("/privacy-policy", controller.GetPrivacyPolicy)
		apiRouter.GET("/about", controller.GetAbout)
		//apiRouter.GET("/midjourney", controller.GetMidjourney)
		apiRouter.GET("/home_page_content", controller.GetHomePageContent)
		apiRouter.GET("/pricing", middleware.HeaderNavModuleAuth("pricing"), controller.GetPricing)
		perfMetricsRoute := apiRouter.Group("/perf-metrics")
		perfMetricsRoute.Use(middleware.HeaderNavModulePublicOrUserAuth("pricing"))
		{
			perfMetricsRoute.GET("/summary", controller.GetPerfMetricsSummary)
			perfMetricsRoute.GET("", controller.GetPerfMetrics)
		}
		// ==============================
		// 请求-响应统计分析:/api/metrics/*
		// ==============================
		metricsRoute := apiRouter.Group("/metrics")
		metricsRoute.Use(middleware.UserAuth())
		{
			// 自助接口(普通用户)— 只能看自己的数据
			metricsRoute.GET("/self/overview", controller.GetSelfMetricsOverview)
			metricsRoute.GET("/self/trend", controller.GetSelfMetricsTrend)

			// 管理员接口
			adminMetrics := metricsRoute.Group("/")
			adminMetrics.Use(middleware.AdminAuth())
			{
				adminMetrics.GET("/overview", controller.GetMetricsOverview)
				adminMetrics.GET("/users", controller.GetUserMetrics)
				adminMetrics.GET("/platforms", controller.GetPlatformMetrics)
				adminMetrics.GET("/platform/:type/channels", controller.GetPlatformChannels)
				adminMetrics.GET("/channel/:id/models", controller.GetChannelModels)
				adminMetrics.GET("/trend", controller.GetMetricsTrend)
				adminMetrics.GET("/errors/top", controller.GetErrorsTop)
				adminMetrics.GET("/errors/trend", controller.GetErrorTrend)
				adminMetrics.GET("/errors/detail", controller.GetErrorsDetail)
				adminMetrics.GET("/settings", controller.GetMetricsSettings)
				adminMetrics.PUT("/settings", controller.UpdateMetricsSettings)
				adminMetrics.GET("/alert-rules", controller.ListRequestAlertRules)
				adminMetrics.POST("/alert-rules", controller.CreateRequestAlertRule)
				adminMetrics.PUT("/alert-rules/:id", controller.UpdateRequestAlertRule)
				adminMetrics.DELETE("/alert-rules/:id", controller.DeleteRequestAlertRule)
				adminMetrics.GET("/alert-events", controller.ListRequestAlertEvents)
				adminMetrics.POST("/alert-test", controller.TestAlertNotification)
			}
		}
		// ==============================
		// 错误日志告警:/api/error-log-alerts/*
		// 注意:前缀不能以 "log" 开头,否则会与 /api/log/ 路由共享 httprouter trie
		// 前缀节点,导致 /api/log 的 trailing-slash 自动重定向失效(404)。
		// ==============================
		// 匿名 ack 端点:企微群里点链接触发,靠 event 内的 token 校验身份。
		// 走 CriticalRateLimit:token 是 64bit 熵事实上无法暴力,加限流是为了防
		// 恶意枚举 event_id + token 造成无节制查库。
		apiRouter.GET("/error-log-alerts/events/:id/ack", middleware.CriticalRateLimit(), controller.AckLogAlertEvent)
		logAlertsRoute := apiRouter.Group("/error-log-alerts")
		logAlertsRoute.Use(middleware.AdminAuth())
		{
			logAlertsRoute.GET("/rules", controller.ListLogAlertRules)
			logAlertsRoute.GET("/rules/:id", controller.GetLogAlertRule)
			logAlertsRoute.POST("/rules", controller.CreateLogAlertRule)
			logAlertsRoute.PUT("/rules/:id", controller.UpdateLogAlertRule)
			logAlertsRoute.PUT("/rules/:id/toggle", controller.ToggleLogAlertRule)
			logAlertsRoute.DELETE("/rules/:id", controller.DeleteLogAlertRule)
			// test 会触发一次真实的 webhook 推送,加限流防误点/恶意刷企微机器人被禁言(91300)
			logAlertsRoute.POST("/rules/:id/test", middleware.CriticalRateLimit(), controller.TestLogAlertRule)
			logAlertsRoute.GET("/events", controller.ListLogAlertEvents)
			logAlertsRoute.GET("/lookup/users", controller.LookupUsersForLogAlert)
			logAlertsRoute.GET("/lookup/tokens", controller.LookupTokensForLogAlert)
		}
		apiRouter.GET("/rankings", middleware.HeaderNavModuleAuth("rankings"), controller.GetRankings)
		apiRouter.GET("/verification", middleware.EmailVerificationRateLimit(), middleware.TurnstileCheck(), controller.SendEmailVerification)
		apiRouter.GET("/reset_password", middleware.CriticalRateLimit(), middleware.TurnstileCheck(), controller.SendPasswordResetEmail)
		apiRouter.POST("/user/reset", middleware.CriticalRateLimit(), anonymousRequestBodyLimit, controller.ResetPassword)
		// OAuth routes - specific routes must come before :provider wildcard
		apiRouter.POST("/oauth/state", middleware.CriticalRateLimit(), middleware.DisableCache(), middleware.TryUserAuth(), anonymousRequestBodyLimit, controller.GenerateOAuthCode)
		apiRouter.POST("/oauth/email/bind", middleware.UserAuth(), middleware.CriticalRateLimit(), controller.EmailBind)
		// Non-standard OAuth (WeChat, Telegram) - keep original routes
		apiRouter.GET("/oauth/wechat", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.WeChatAuth)
		apiRouter.POST("/oauth/wechat/bind", middleware.UserAuth(), middleware.CriticalRateLimit(), controller.WeChatBind)
		apiRouter.GET("/oauth/telegram/login", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.TelegramLogin)
		apiRouter.POST("/oauth/telegram/bind/start", middleware.UserAuth(), middleware.CriticalRateLimit(), middleware.DisableCache(), controller.TelegramBindStart)
		apiRouter.GET("/oauth/telegram/bind/:flow_token", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.TelegramBind)
		// Standard OAuth providers (GitHub, Discord, OIDC, LinuxDO) - unified route
		apiRouter.GET("/oauth/:provider", middleware.CriticalRateLimit(), middleware.DisableCache(), middleware.TryUserAuth(), controller.HandleOAuth)
		apiRouter.GET("/ratio_config", middleware.CriticalRateLimit(), controller.GetRatioConfig)

		apiRouter.POST("/stripe/webhook", anonymousRequestBodyLimit, controller.StripeWebhook)
		apiRouter.POST("/creem/webhook", anonymousRequestBodyLimit, controller.CreemWebhook)
		apiRouter.POST("/waffo/webhook", anonymousRequestBodyLimit, controller.WaffoWebhook)
		// :env separates test vs prod URLs so the operator can register each
		// in Pancake's matching webhook slot; handler enforces env match.
		apiRouter.POST("/waffo-pancake/webhook/:env", anonymousRequestBodyLimit, controller.WaffoPancakeWebhook)

		// Universal secure verification routes
		apiRouter.POST("/verify", middleware.UserAuth(), middleware.CriticalRateLimit(), middleware.DisableCache(), controller.UniversalVerify)

		// Public VIP stats page (password-gated, no auth required)
		apiRouter.POST("/vip_stats/verify", controller.VerifyVipStatsPassword)
		apiRouter.GET("/vip_stats/detail", controller.GetVipStatsDetail)
		apiRouter.GET("/vip_stats/trend", controller.GetVipStatsTrend)

		userRoute := apiRouter.Group("/user")
		{
			userRoute.POST("/auth/refresh", middleware.SessionCookieOriginGuard(), middleware.CriticalRateLimit(), middleware.DisableCache(), controller.RefreshAuth)
			userRoute.POST("/auth/logout", middleware.SessionCookieOriginGuard(), middleware.CriticalRateLimit(), middleware.DisableCache(), controller.AuthLogout)
			userRoute.POST("/register", middleware.CriticalRateLimit(), anonymousRequestBodyLimit, middleware.TurnstileCheck(), controller.Register)
			userRoute.POST("/login", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, middleware.TurnstileCheck(), controller.Login)
			userRoute.POST("/login/2fa", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.Verify2FALogin)
			userRoute.POST("/passkey/login/begin", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.PasskeyLoginBegin)
			userRoute.POST("/passkey/login/finish", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.PasskeyLoginFinish)
			//userRoute.POST("/tokenlog", middleware.CriticalRateLimit(), controller.TokenLog)
			userRoute.POST("/epay/notify", anonymousRequestBodyLimit, controller.EpayNotify)
			userRoute.GET("/epay/notify", controller.EpayNotify)
			userRoute.GET("/groups", controller.GetUserGroups)

			selfRoute := userRoute.Group("/")
			selfRoute.Use(middleware.UserAuth())
			{
				selfRoute.GET("/sessions", middleware.DisableCache(), controller.GetLoginSessions)
				selfRoute.DELETE("/sessions/:sid", middleware.DisableCache(), controller.DeleteLoginSession)
				selfRoute.POST("/sessions/revoke-others", middleware.DisableCache(), controller.RevokeOtherLoginSessions)
				selfRoute.GET("/self/groups", controller.GetUserGroups)
				selfRoute.GET("/self", controller.GetSelf)
				selfRoute.GET("/self/quota-history", controller.GetSelfQuotaHistory)
				selfRoute.GET("/credit/statement", controller.GetCreditStatement)
				selfRoute.GET("/models", controller.GetUserModels)
				selfRoute.PUT("/self", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.UpdateSelf)
				selfRoute.DELETE("/self", controller.DeleteSelf)
				selfRoute.GET("/token", middleware.DisableCache(), controller.GenerateAccessToken)
				selfRoute.GET("/passkey", controller.PasskeyStatus)
				selfRoute.POST("/passkey/register/begin", middleware.DisableCache(), controller.PasskeyRegisterBegin)
				selfRoute.POST("/passkey/register/finish", middleware.DisableCache(), controller.PasskeyRegisterFinish)
				selfRoute.POST("/passkey/verify/begin", middleware.DisableCache(), controller.PasskeyVerifyBegin)
				selfRoute.POST("/passkey/verify/finish", middleware.DisableCache(), controller.PasskeyVerifyFinish)
				selfRoute.DELETE("/passkey", middleware.DisableCache(), controller.PasskeyDelete)
				selfRoute.GET("/aff", controller.GetAffCode)
				// 邀请用户统计：卡片对所有用户开放；图表和表格在 handler 内校验商务账号
				selfRoute.GET("/inviter_stats/cards", controller.GetInviterStatCards)
				selfRoute.GET("/inviter_stats/charts", controller.GetInviterCharts)
				selfRoute.GET("/inviter_stats/summary", controller.GetInviterSummary)
				selfRoute.GET("/inviter_stats/daily", controller.GetInviterDaily)
				selfRoute.GET("/topup/info", controller.GetTopUpInfo)
				selfRoute.GET("/topup/self", controller.GetUserTopUps)
				selfRoute.POST("/topup", middleware.CriticalRateLimit(), controller.TopUp)
				selfRoute.POST("/pay", middleware.CriticalRateLimit(), controller.RequestEpay)
				selfRoute.POST("/amount", controller.RequestAmount)
				selfRoute.POST("/stripe/pay", middleware.CriticalRateLimit(), controller.RequestStripePay)
				selfRoute.POST("/stripe/amount", controller.RequestStripeAmount)
				selfRoute.POST("/creem/pay", middleware.CriticalRateLimit(), controller.RequestCreemPay)
				selfRoute.POST("/waffo/amount", controller.RequestWaffoAmount)
				selfRoute.POST("/waffo/pay", middleware.CriticalRateLimit(), controller.RequestWaffoPay)
				selfRoute.POST("/waffo-pancake/amount", controller.RequestWaffoPancakeAmount)
				selfRoute.POST("/waffo-pancake/pay", middleware.CriticalRateLimit(), controller.RequestWaffoPancakePay)
				selfRoute.POST("/aff_transfer", controller.TransferAffQuota)
				selfRoute.PUT("/setting", controller.UpdateUserSetting)

				// 2FA routes
				selfRoute.GET("/2fa/status", controller.Get2FAStatus)
				selfRoute.POST("/2fa/setup", middleware.DisableCache(), controller.Setup2FA)
				selfRoute.POST("/2fa/enable", middleware.DisableCache(), controller.Enable2FA)
				selfRoute.POST("/2fa/disable", middleware.DisableCache(), controller.Disable2FA)
				selfRoute.POST("/2fa/backup_codes", middleware.DisableCache(), controller.RegenerateBackupCodes)

				// Check-in routes
				selfRoute.GET("/checkin", controller.GetCheckinStatus)
				selfRoute.POST("/checkin", middleware.TurnstileCheck(), controller.DoCheckin)

				// Custom OAuth bindings
				selfRoute.GET("/oauth/bindings", controller.GetUserOAuthBindings)
				selfRoute.DELETE("/oauth/bindings/:provider_id", controller.UnbindCustomOAuth)
			}

			adminRoute := userRoute.Group("/")
			adminRoute.Use(middleware.AdminAuth())
			{
				adminRoute.GET("/", controller.GetAllUsers)
				adminRoute.GET("/topup", controller.GetAllTopUps)
				adminRoute.POST("/topup/complete", controller.AdminCompleteTopUp)
				adminRoute.GET("/search", controller.SearchUsers)
				adminRoute.GET("/:id/quota-history", controller.GetUserQuotaHistory)
				// 用户级可见分组与倍率。读取的是同样敏感的商业条款，
				// 与写入口使用同一权限，避免只收回写权限后仍能读到倍率。
				adminRoute.GET("/:id/pricing_groups", middleware.RequirePermission(authz.PricingGroupAuthorize), controller.GetUserPricingGroupsAdmin)
				adminRoute.PUT("/:id/pricing_groups", middleware.RequirePermission(authz.PricingGroupAuthorize), controller.UpdateUserPricingGroupsAdmin)
				// 按用户批量套用：把源用户的授权整表复制过来。
				adminRoute.POST("/:id/pricing_groups/copy_from", middleware.RequirePermission(authz.PricingGroupAuthorize), controller.CopyUserPricingGroupsAdmin)
				// 按用户分组批量套用：把源用户的授权套给指定用户分组下的全部用户。
				adminRoute.POST("/batch_pricing_groups", middleware.RequirePermission(authz.PricingGroupAuthorize), controller.BatchCopyUserPricingGroupsAdmin)
				adminRoute.GET("/:id/oauth/bindings", controller.GetUserOAuthBindingsByAdmin)
				adminRoute.DELETE("/:id/oauth/bindings/:provider_id", controller.UnbindCustomOAuthByAdmin)
				adminRoute.DELETE("/:id/bindings/:binding_type", controller.AdminClearUserBinding)
				adminRoute.GET("/:id", controller.GetUser)
				adminRoute.POST("/", middleware.RequirePermission(authz.UserAdd), controller.CreateUser)
				adminRoute.POST("/manage", controller.ManageUser)
				adminRoute.POST("/batch_vip", controller.BatchMarkVipCustomer)
				adminRoute.POST("/batch_online_topup", controller.BatchSetAllowOnlineTopup)
				adminRoute.POST("/business_channel", controller.SetUserBusinessChannel)
				adminRoute.POST("/mark_agent", controller.MarkUserAsAgent)
				adminRoute.POST("/unmark_agent", controller.UnmarkUserAsAgent)
				adminRoute.GET("/:id/agent_apikey", controller.GetAgentApikey)
				adminRoute.GET("/tg_notify", controller.GetTgNotifySettings)
				adminRoute.PUT("/tg_notify", controller.UpdateTgNotifySettings)
				adminRoute.POST("/tg_notify/trigger", controller.TriggerTgNotifyManually)
				adminRoute.POST("/tg_notify/low_balance_trigger", controller.TriggerVipLowBalanceManually)
				adminRoute.POST("/vip_stats/backfill", controller.BackfillVipDailyStats)
				adminRoute.POST("/vip_stats/backfill_hourly", controller.BackfillVipHourlyStats)
				adminRoute.PUT("/", middleware.RequirePermission(authz.UserWrite), controller.UpdateUser)
				adminRoute.DELETE("/:id", controller.DeleteUser)
				adminRoute.DELETE("/:id/reset_passkey", controller.AdminResetPasskey)

				// Admin 2FA routes
				adminRoute.GET("/2fa/stats", controller.Admin2FAStats)
				adminRoute.DELETE("/:id/2fa", controller.AdminDisable2FA)
			}
		}

		// Subscription billing (plans, purchase, admin management)
		subscriptionRoute := apiRouter.Group("/subscription")
		subscriptionRoute.Use(middleware.UserAuth())
		{
			subscriptionRoute.GET("/plans", controller.GetSubscriptionPlans)
			subscriptionRoute.GET("/self", controller.GetSubscriptionSelf)
			subscriptionRoute.PUT("/self/preference", controller.UpdateSubscriptionPreference)
			subscriptionRoute.POST("/balance/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestBalancePay)
			subscriptionRoute.POST("/epay/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestEpay)
			subscriptionRoute.POST("/stripe/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestStripePay)
			subscriptionRoute.POST("/creem/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestCreemPay)
			subscriptionRoute.POST("/waffo-pancake/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestWaffoPancakePay)
		}
		subscriptionAdminRoute := apiRouter.Group("/subscription/admin")
		subscriptionAdminRoute.Use(middleware.AdminAuth())
		{
			subscriptionAdminRoute.GET("/plans", controller.AdminListSubscriptionPlans)
			subscriptionAdminRoute.POST("/plans", controller.AdminCreateSubscriptionPlan)
			subscriptionAdminRoute.PUT("/plans/:id", controller.AdminUpdateSubscriptionPlan)
			subscriptionAdminRoute.PATCH("/plans/:id", controller.AdminUpdateSubscriptionPlanStatus)
			subscriptionAdminRoute.POST("/bind", controller.AdminBindSubscription)
			subscriptionAdminRoute.POST("/plans/:id/subscriptions/reset", controller.AdminResetPlanSubscriptions)

			// User subscription management (admin)
			subscriptionAdminRoute.GET("/users/:id/subscriptions", controller.AdminListUserSubscriptions)
			subscriptionAdminRoute.POST("/users/:id/subscriptions", controller.AdminCreateUserSubscription)
			subscriptionAdminRoute.POST("/users/:id/subscriptions/reset", controller.AdminResetUserSubscriptionsByPlan)
			subscriptionAdminRoute.POST("/user_subscriptions/:id/invalidate", controller.AdminInvalidateUserSubscription)
			subscriptionAdminRoute.DELETE("/user_subscriptions/:id", controller.AdminDeleteUserSubscription)
		}

		// Subscription payment callbacks (no auth)
		apiRouter.POST("/subscription/epay/notify", anonymousRequestBodyLimit, controller.SubscriptionEpayNotify)
		apiRouter.GET("/subscription/epay/notify", controller.SubscriptionEpayNotify)
		apiRouter.GET("/subscription/epay/return", controller.SubscriptionEpayReturn)
		apiRouter.POST("/subscription/epay/return", anonymousRequestBodyLimit, controller.SubscriptionEpayReturn)
		optionRoute := apiRouter.Group("/option")
		optionRoute.Use(middleware.RootAuth())
		{
			optionRoute.GET("/", controller.GetOptions)
			optionRoute.PUT("/legacy-group-batch", controller.BatchUpdateLegacyGroupOptions)
			optionRoute.PUT("/", controller.UpdateOption)
			optionRoute.POST("/payment_compliance", controller.ConfirmPaymentCompliance)
			optionRoute.GET("/channel_affinity_cache", controller.GetChannelAffinityCacheStats)
			optionRoute.DELETE("/channel_affinity_cache", controller.ClearChannelAffinityCache)
			optionRoute.POST("/rest_model_ratio", controller.ResetModelRatio)
			optionRoute.GET("/waffo-pancake/catalog", controller.ListWaffoPancakeCatalog)
			optionRoute.POST("/waffo-pancake/pair", controller.CreateWaffoPancakePair)
			optionRoute.POST("/waffo-pancake/save", controller.SaveWaffoPancake)
			optionRoute.POST("/waffo-pancake/subscription-product", controller.CreateWaffoPancakeSubscriptionProduct)
			optionRoute.GET("/waffo-pancake/subscription-product-options", controller.ListWaffoPancakeSubscriptionProductOptions)
		}

		// 蒸馏检测（docs/distill-detection-plan.md）。
		//
		// ⛔ 命中记录与配置的权限不同（规格 §17.1）：
		//   - /hits 是**个人中心**功能，普通用户能查自己的记录，所以用 UserAuth；
		//     作用域由控制器强制（非管理员只能看自己），不靠前端藏参数。
		//   - 其余是配置/试判/测试告警，仍要 AdminAuth（运营也要能配，不能只给 root）。
		distillRoute := apiRouter.Group("/distill_detect")
		{
			distillRoute.GET("/hits", middleware.UserAuth(), controller.ListDistillHits)
			// Jev 调用流水：每次真实调用一行（失败也记）。**管理员专用**——
			// 这是运营排查判定服务的工具，不开放给普通用户。
			distillRoute.GET("/jev_calls", middleware.AdminAuth(), controller.ListDistillJevCalls)
			distillRoute.GET("/jev_calls/by_user", middleware.AdminAuth(), controller.ListDistillJevCallsByUser)

			distillSettingRoute := distillRoute.Group("")
			distillSettingRoute.Use(middleware.AdminAuth())
			{
				distillSettingRoute.GET("/setting", controller.GetDistillDetectSetting)
				distillSettingRoute.PUT("/setting", controller.UpdateDistillDetectSetting)
				distillSettingRoute.POST("/test", controller.TestDistill)
				distillSettingRoute.POST("/alert_test", controller.TestDistillAlert)
				// 一键清空运行态（规格 §20）：误判后立刻解除，不用等 TTL。
				distillSettingRoute.POST("/clear_cache", controller.ClearDistillCache)
			}
		}

		// Custom OAuth provider management (root only)
		customOAuthRoute := apiRouter.Group("/custom-oauth-provider")
		customOAuthRoute.Use(middleware.RootAuth())
		{
			customOAuthRoute.POST("/discovery", controller.FetchCustomOAuthDiscovery)
			customOAuthRoute.GET("/", controller.GetCustomOAuthProviders)
			customOAuthRoute.GET("/:id", controller.GetCustomOAuthProvider)
			customOAuthRoute.POST("/", controller.CreateCustomOAuthProvider)
			customOAuthRoute.PUT("/:id", controller.UpdateCustomOAuthProvider)
			customOAuthRoute.DELETE("/:id", controller.DeleteCustomOAuthProvider)
		}
		performanceRoute := apiRouter.Group("/performance")
		performanceRoute.Use(middleware.RootAuth())
		{
			performanceRoute.GET("/stats", controller.GetPerformanceStats)
			performanceRoute.DELETE("/disk_cache", controller.ClearDiskCache)
			performanceRoute.POST("/reset_stats", controller.ResetPerformanceStats)
			performanceRoute.POST("/gc", controller.ForceGC)
			performanceRoute.GET("/logs", controller.GetLogFiles)
			performanceRoute.DELETE("/logs", controller.CleanupLogFiles)
		}
		ratioSyncRoute := apiRouter.Group("/ratio_sync")
		ratioSyncRoute.Use(middleware.RootAuth())
		{
			ratioSyncRoute.GET("/channels", controller.GetSyncableChannels)
			ratioSyncRoute.POST("/fetch", controller.FetchUpstreamRatios)
		}
		registerChannelRoutes(apiRouter)
		registerUpstreamRoutes(apiRouter)
		registerAuthzRoutes(apiRouter)
		tokenRoute := apiRouter.Group("/token")
		tokenRoute.Use(middleware.UserAuth())
		{
			tokenRoute.GET("/", controller.GetAllTokens)
			tokenRoute.GET("/search", middleware.SearchRateLimit(), controller.SearchTokens)
			tokenRoute.GET("/:id", controller.GetToken)
			tokenRoute.POST("/:id/key", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.GetTokenKey)
			tokenRoute.POST("/", controller.AddToken)
			tokenRoute.PUT("/", controller.UpdateToken)
			tokenRoute.DELETE("/:id", controller.DeleteToken)
			tokenRoute.POST("/batch", controller.DeleteTokenBatch)
			tokenRoute.POST("/batch/keys", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.GetTokenKeysBatch)
		}

		usageRoute := apiRouter.Group("/usage")
		usageRoute.Use(middleware.CORS(), middleware.CriticalRateLimit())
		{
			tokenUsageRoute := usageRoute.Group("/token")
			tokenUsageRoute.Use(middleware.TokenAuthReadOnly())
			{
				tokenUsageRoute.GET("/", controller.GetTokenUsage)
			}
		}

		// 白名单 apikey 接口组：
		//   /info                 — 代理身份 apikey 查询自身账户概况（handler 内校验 IsAgentToken）
		//   /model_pricing        — 管理员 apikey 拉全量模型定价（handler 内校验 role>=admin 且非 agent token）
		//   /group_ratio          — 管理员 apikey 拉全量分组定价（同上）
		agentRoute := apiRouter.Group("/agent")
		agentRoute.Use(middleware.CORS(), middleware.TokenAuthReadOnly())
		{
			agentRoute.GET("/info", controller.GetAgentInfo)
			agentRoute.GET("/model_pricing", controller.GetModelPricingForSync)
			agentRoute.GET("/model_tables", controller.GetModelTablesForSync)
			agentRoute.GET("/group_ratio", controller.GetGroupRatioForSync)
		}

		redemptionRoute := apiRouter.Group("/redemption")
		redemptionRoute.Use(middleware.AdminAuth())
		{
			redemptionRoute.GET("/", controller.GetAllRedemptions)
			redemptionRoute.GET("/search", controller.SearchRedemptions)
			redemptionRoute.GET("/:id", controller.GetRedemption)
			redemptionRoute.POST("/", controller.AddRedemption)
			redemptionRoute.PUT("/", controller.UpdateRedemption)
			redemptionRoute.DELETE("/invalid", controller.DeleteInvalidRedemption)
			redemptionRoute.DELETE("/:id", controller.DeleteRedemption)
		}
		logRoute := apiRouter.Group("/log")
		logRoute.GET("/", middleware.AdminAuth(), controller.GetAllLogs)
		logRoute.GET("/stat", middleware.AdminAuth(), controller.GetLogsStat)
		logRoute.GET("/self/stat", middleware.UserAuth(), controller.GetLogsSelfStat)
		logRoute.GET("/channel_affinity_usage_cache", middleware.AdminAuth(), controller.GetChannelAffinityUsageCacheStats)
		logRoute.GET("/search", middleware.AdminAuth(), controller.SearchAllLogs)
		logRoute.GET("/self", middleware.UserAuth(), controller.GetUserLogs)
		logRoute.GET("/self/search", middleware.UserAuth(), middleware.SearchRateLimit(), controller.SearchUserLogs)

		systemTaskRoute := apiRouter.Group("/system-task")
		systemTaskRoute.Use(middleware.RootAuth())
		{
			systemTaskRoute.POST("/log-cleanup", controller.CreateLogCleanupSystemTask)
			systemTaskRoute.POST("/log-export", controller.CreateUsageLogExportSystemTask)
			systemTaskRoute.GET("/list", controller.ListSystemTasks)
			systemTaskRoute.GET("/current", controller.GetCurrentSystemTask)
			systemTaskRoute.GET("/:task_id", controller.GetSystemTask)
		}
		systemInfoRoute := apiRouter.Group("/system-info")
		systemInfoRoute.Use(middleware.RootAuth())
		{
			systemInfoRoute.GET("/instances", controller.ListSystemInstances)
			systemInfoRoute.DELETE("/stale-instances", controller.DeleteStaleSystemInstances)
			systemInfoRoute.DELETE("/instances/:node_name", controller.DeleteStaleSystemInstance)
		}

		dataRoute := apiRouter.Group("/data")
		dataRoute.GET("/", middleware.AdminAuth(), controller.GetAllQuotaDates)
		dataRoute.GET("/users", middleware.AdminAuth(), controller.GetQuotaDatesByUser)
		dataRoute.GET("/promotion", middleware.AdminAuth(), controller.GetPromotionStats)
		dataRoute.GET("/self", middleware.UserAuth(), controller.GetUserQuotaDates)
		dataRoute.GET("/token_stats/summary/self", middleware.UserAuth(), controller.GetTokenStatsSummary)
		dataRoute.GET("/token_stats/top/self", middleware.UserAuth(), controller.GetTokenStatsTop)
		dataRoute.GET("/token_stats/exhausting/self", middleware.UserAuth(), controller.GetTokenStatsExhausting)
		dataRoute.GET("/token_stats/daily/self", middleware.UserAuth(), controller.GetTokenStatsDaily)

		// 数据看板 -> 新用户统计 tab（admin only）
		userStatsRoute := apiRouter.Group("/user_stats")
		userStatsRoute.Use(middleware.AdminAuth())
		{
			userStatsRoute.GET("/cards", controller.GetUserStatsCards)
			userStatsRoute.GET("/top_users", controller.GetUserStatsTopUsers)
			userStatsRoute.GET("/recharge_trend", controller.GetUserStatsRechargeTrend)
			userStatsRoute.GET("/channel_pie", controller.GetUserStatsChannelPie)
			userStatsRoute.GET("/filter_options", controller.GetUserStatsFilterOptions)
			userStatsRoute.GET("/consumption_trend", controller.GetUserStatsConsumptionTrend)
			userStatsRoute.GET("/details", controller.GetUserStatsDetails)
			userStatsRoute.GET("/details_daily", controller.GetUserStatsDetailsDaily)
			userStatsRoute.GET("/details_singleday", controller.GetUserStatsDetailsSingleDay)
			userStatsRoute.GET("/details_singleday/export", controller.ExportUserStatsDetailsSingleDay)
			userStatsRoute.GET("/user_trend", controller.GetUserStatsUserTrend)
			userStatsRoute.POST("/repair_tokens", controller.RepairUserStatsTokens)
		}

		// 数据看板 -> 充值-授信统计 tab（admin only）
		creditStatsRoute := apiRouter.Group("/credit_stats")
		creditStatsRoute.Use(middleware.AdminAuth())
		{
			creditStatsRoute.GET("/confirmation", controller.GetCreditConfirmation)
			creditStatsRoute.POST("/confirmation/freeze", middleware.RequirePermission(authz.CreditStatsConfirmationEdit), controller.FreezeCreditConfirmation)
			creditStatsRoute.POST("/confirmation/confirm", middleware.RequirePermission(authz.CreditStatsConfirmationEdit), controller.ConfirmCreditConfirmation)
			creditStatsRoute.POST("/confirmation/enable", middleware.RequirePermission(authz.CreditStatsConfirmationEdit), controller.EnableCreditConfirmation)
			creditStatsRoute.GET("/summary", controller.GetCreditStatsSummary)
			creditStatsRoute.GET("/trend", controller.GetCreditStatsTrend)
			creditStatsRoute.GET("/details_summary", controller.GetCreditDetailsSummary)
			creditStatsRoute.GET("/details_monthly", controller.GetCreditDetailsMonthly)
			creditStatsRoute.GET("/records", controller.GetCreditRepaymentRecords)
			creditStatsRoute.GET("/amount_details", controller.GetCreditAmountDetails)
			creditStatsRoute.POST("/repayment", middleware.RequirePermission(authz.CreditStatsRepaymentEdit), controller.CreateCreditRepayment)
			creditStatsRoute.POST("/disposal", middleware.RequirePermission(authz.CreditStatsRepaymentEdit), controller.CreateCreditDisposal)
			creditStatsRoute.POST("/backfill", middleware.RequirePermission(authz.CreditStatsRepaymentEdit), controller.CreateCreditBackfill)
		}
		dataRoute.GET("/flow", middleware.AdminAuth(), controller.GetAllFlowQuotaDates)
		dataRoute.GET("/flow/self", middleware.UserAuth(), controller.GetUserFlowQuotaDates)

		logRoute.Use(middleware.CORS(), middleware.CriticalRateLimit())
		{
			logRoute.GET("/token", middleware.TokenAuthReadOnly(), controller.GetLogByKey)
		}
		groupRoute := apiRouter.Group("/group")
		groupRoute.Use(middleware.AdminAuth())
		{
			groupRoute.GET("/", controller.GetGroups)
			// 只读用户分组名：用户抽屉与用户列表筛选使用，不要求定价分组写权限。
			groupRoute.GET("/user_groups", controller.GetUserGroupNames)
		}

		// 定价分组管理（管理员）
		pricingGroupRoute := apiRouter.Group("/pricing_groups")
		pricingGroupRoute.Use(middleware.AdminAuth())
		{
			pricingGroupRoute.GET("/", middleware.RequirePermission(authz.PricingGroupAuthorize), controller.GetPricingGroupsAdmin)
			pricingGroupRoute.POST("/", middleware.RequirePermission(authz.PricingGroupWrite), controller.CreatePricingGroup)
			pricingGroupRoute.PUT("/:id", middleware.RequirePermission(authz.PricingGroupWrite), controller.UpdatePricingGroup)
			// 一次性实体化：把旧分组配置展开到定价分组与用户授权。
			pricingGroupRoute.POST("/migrate", middleware.RequirePermission(authz.PricingGroupMigrate), controller.MigratePricingGroups)
			// 管理用户分组默认可见模板。
			pricingGroupRoute.GET("/user_group_defaults", middleware.RequirePermission(authz.PricingGroupWrite), controller.GetUserGroupPricingDefaults)
			pricingGroupRoute.PUT("/user_group_defaults/:group", middleware.RequirePermission(authz.PricingGroupWrite), controller.UpdateUserGroupPricingDefaults)
			pricingGroupRoute.DELETE("/user_group_defaults/:group", middleware.RequirePermission(authz.PricingGroupWrite), controller.DeleteUserGroup)
			// 清理不再对应任何用户分组的充值倍率键：控制器内部再校验 root。
			pricingGroupRoute.DELETE("/topup_orphans/:group", middleware.RequirePermission(authz.PricingGroupWrite), controller.ClearTopupOrphan)
			// 旧配置里有、定价分组表里没有的分组名（只读清单）。
			pricingGroupRoute.GET("/legacy_unmigrated", middleware.RequirePermission(authz.PricingGroupAuthorize), controller.GetLegacyUnmigratedGroups)
			pricingGroupRoute.GET("/:id", middleware.RequirePermission(authz.PricingGroupAuthorize), controller.GetPricingGroupDetail)
		}

		prefillGroupRoute := apiRouter.Group("/prefill_group")
		prefillGroupRoute.Use(middleware.AdminAuth())
		{
			prefillGroupRoute.GET("/", controller.GetPrefillGroups)
			prefillGroupRoute.POST("/", controller.CreatePrefillGroup)
			prefillGroupRoute.PUT("/", controller.UpdatePrefillGroup)
			prefillGroupRoute.DELETE("/:id", controller.DeletePrefillGroup)
		}

		mjRoute := apiRouter.Group("/mj")
		mjRoute.GET("/self", middleware.UserAuth(), controller.GetUserMidjourney)
		mjRoute.GET("/", middleware.AdminAuth(), controller.GetAllMidjourney)

		taskRoute := apiRouter.Group("/task")
		{
			taskRoute.GET("/self", middleware.UserAuth(), controller.GetUserTask)
			taskRoute.GET("/", middleware.AdminAuth(), controller.GetAllTask)
		}

		vendorRoute := apiRouter.Group("/vendors")
		vendorRoute.Use(middleware.AdminAuth())
		{
			vendorRoute.GET("/", controller.GetAllVendors)
			vendorRoute.GET("/search", controller.SearchVendors)
			vendorRoute.GET("/:id", controller.GetVendorMeta)
			vendorRoute.POST("/", controller.CreateVendorMeta)
			vendorRoute.PUT("/", controller.UpdateVendorMeta)
			vendorRoute.DELETE("/:id", controller.DeleteVendorMeta)
		}

		modelsRoute := apiRouter.Group("/models")
		modelsRoute.Use(middleware.AdminAuth())
		{
			modelsRoute.GET("/sync_upstream/preview", controller.SyncUpstreamPreview)
			modelsRoute.POST("/sync_upstream", controller.SyncUpstreamModels)
			modelsRoute.GET("/missing", controller.GetMissingModels)
			modelsRoute.GET("/", controller.GetAllModelsMeta)
			modelsRoute.GET("/search", controller.SearchModelsMeta)
			modelsRoute.GET("/:id", controller.GetModelMeta)
			modelsRoute.POST("/", controller.CreateModelMeta)
			modelsRoute.PUT("/", controller.UpdateModelMeta)
			modelsRoute.DELETE("/:id", controller.DeleteModelMeta)
		}

		// Deployments (model deployment management)
		deploymentsRoute := apiRouter.Group("/deployments")
		deploymentsRoute.Use(middleware.AdminAuth())
		{
			deploymentsRoute.GET("/settings", controller.GetModelDeploymentSettings)
			deploymentsRoute.POST("/settings/test-connection", controller.TestIoNetConnection)
			deploymentsRoute.GET("/", controller.GetAllDeployments)
			deploymentsRoute.GET("/search", controller.SearchDeployments)
			deploymentsRoute.POST("/test-connection", controller.TestIoNetConnection)
			deploymentsRoute.GET("/hardware-types", controller.GetHardwareTypes)
			deploymentsRoute.GET("/locations", controller.GetLocations)
			deploymentsRoute.GET("/available-replicas", controller.GetAvailableReplicas)
			deploymentsRoute.POST("/price-estimation", controller.GetPriceEstimation)
			deploymentsRoute.GET("/check-name", controller.CheckClusterNameAvailability)
			deploymentsRoute.POST("/", controller.CreateDeployment)

			deploymentsRoute.GET("/:id", controller.GetDeployment)
			deploymentsRoute.GET("/:id/logs", controller.GetDeploymentLogs)
			deploymentsRoute.GET("/:id/containers", controller.ListDeploymentContainers)
			deploymentsRoute.GET("/:id/containers/:container_id", controller.GetContainerDetails)
			deploymentsRoute.PUT("/:id", controller.UpdateDeployment)
			deploymentsRoute.PUT("/:id/name", controller.UpdateDeploymentName)
			deploymentsRoute.POST("/:id/extend", controller.ExtendDeployment)
			deploymentsRoute.DELETE("/:id", controller.DeleteDeployment)
		}
	}

	openApiRouter := router.Group("/openapi")
	openApiRouter.Use(middleware.RouteTag("openapi"))
	openApiRouter.Use(gzip.Gzip(gzip.DefaultCompression))
	openApiRouter.Use(middleware.BodyStorageCleanup())
	openApiRouter.Use(middleware.GlobalAPIRateLimit())
	openApiRouter.Use(middleware.OpenAPIAuth())
	{
		openChannelRoute := openApiRouter.Group("/channel")
		{
			openChannelRoute.POST("/", controller.UpsertChannel)
		}
	}
}
