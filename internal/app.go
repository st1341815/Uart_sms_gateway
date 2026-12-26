package internal

import (
	"context"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/dushixiang/uart_sms_forwarder/config"
	"github.com/dushixiang/uart_sms_forwarder/internal/handler"
	"github.com/dushixiang/uart_sms_forwarder/internal/middleware"
	"github.com/dushixiang/uart_sms_forwarder/internal/models"
	"github.com/dushixiang/uart_sms_forwarder/internal/repo"
	"github.com/dushixiang/uart_sms_forwarder/internal/service"
	"github.com/dushixiang/uart_sms_forwarder/internal/version"
	"github.com/dushixiang/uart_sms_forwarder/web"
	"github.com/go-orz/orz"
	"github.com/labstack/echo/v4"
	echomiddleware "github.com/labstack/echo/v4/middleware"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// Handlers 所有Handler的集合
type Handlers struct {
	Auth           *handler.AuthHandler
	Credential     *handler.CredentialHandler
	OpenAPI        *handler.OpenAPIHandler
	OpenAPIAdmin   *handler.OpenAPIAdminHandler
	Property       *handler.PropertyHandler
	TextMessage    *handler.TextMessageHandler
	Serial         *handler.SerialHandler
	ScheduledTask  *handler.ScheduledTaskHandler
	SelfCheck      *handler.SelfCheckHandler
	Probe          *handler.ProbeHandler
	AutoDetect     *handler.AutoDetectHandler
	Backup         *handler.BackupHandler
	BackupSchedule *handler.BackupScheduleHandler
	// Log 系统日志在线查看（只读，见 handler/log_handler.go 的注释）
	Log *handler.LogHandler

	// 安卓客户端接入（阶段 3）
	ClientAdmin *handler.ClientAdminHandler
	ClientAPI   *handler.ClientAPIHandler
	// ClientAuth 客户端签名校验中间件，独立端口也要用同一份
	ClientAuth echo.MiddlewareFunc
	// ClientUserAuth 客户端账号登录态中间件（第二层闸门），独立端口同样共用
	ClientUserAuth echo.MiddlewareFunc
}

func Run(configPath string) {
	// configPath 要传给 setup：备份/恢复需要「备份配置」和「把配置写回去」，
	// 而 orz.App 不暴露自己加载的配置文件路径。
	err := orz.Quick(configPath, func(app *orz.App) error {
		return setup(app, configPath)
	})
	if err != nil {
		log.Fatal(err)
	}
}

func setup(app *orz.App, configPath string) error {
	logger := app.Logger()
	db := app.GetDatabase()

	// 1. 数据库迁移
	if err := autoMigrate(db); err != nil {
		logger.Error("数据库迁移失败", zap.Error(err))
		return err
	}

	// 1.1 给历史会话补初始已读位点。
	//
	// 位点为空 = 「一切都没读过」。不 seed 的话，升级到本版本后第一次打开
	// 客户端，已有的几百个老会话会全部标红，真正的未读反而看不见。
	// 幂等（INSERT OR IGNORE），失败不阻断启动：最坏结果只是老会话全显未读，
	// 用户在 App 里点一次「全部已读」即可自愈。
	if _, err := service.NewConversationCursorService(logger, db).
		EnsureSeeded(context.Background()); err != nil {
		logger.Warn("初始化会话已读位点失败（不影响启动）", zap.Error(err))
	}

	// 2. 读取应用配置
	var appConfig config.AppConfig
	_config := app.GetConfig()
	if _config != nil {
		if err := _config.App.Unmarshal(&appConfig); err != nil {
			logger.Error("读取配置失败", zap.Error(err))
			return err
		}
	}

	// 3. 设置默认值
	setDefaultConfig(&appConfig, logger)

	// 3.1 确保 JWT Secret 可用：空/占位/过短时生成一次并落盘复用。
	//     绝不能随机生成——它同时是 AK/SK 密文的派生源，换一次所有 Secret 全部失效。
	if err := ensureJWTSecret(&appConfig, logger); err != nil {
		logger.Error("初始化 JWT Secret 失败", zap.Error(err))
		return err
	}

	// 3.2 加载密钥环：把「当前 + 历史」JWT Secret 记到 data/.keyring。
	//     历史密钥只用于解旧密文（见 CredMigration），加密永远用当前密钥。
	keyring, err := service.LoadKeyring(logger, appConfig.JWT.Secret)
	if err != nil {
		logger.Error("初始化密钥环失败", zap.Error(err))
		return err
	}
	historySecrets := keyring.History()

	// 4. 初始化 Repository
	textMessageRepo := repo.NewTextMessageRepo(db)

	// 5. 初始化 Service
	propertyService := service.NewPropertyService(logger, db)
	notifier := service.NewNotifier(logger)
	textMessageService := service.NewTextMessageService(logger, textMessageRepo)

	// 初始化默认配置
	ctx := context.Background()
	if err := propertyService.InitializeDefaultConfigs(ctx); err != nil {
		logger.Error("初始化默认配置失败", zap.Error(err))
	}

	// 6. 初始化设备管理器（替代原来的单设备 SerialService）
	deviceManager := service.NewDeviceManager(
		logger,
		appConfig.Serial,
		textMessageService,
		notifier,
		propertyService,
	)

	// 初始化所有设备
	if err := deviceManager.Initialize(); err != nil {
		logger.Error("初始化设备管理器失败", zap.Error(err))
		return err
	}

	// 6.1 串口自动发现：模组热插拔后 ttyACM/by-path 会变，过去的处理是
	//     人手改 config.yaml + 重建容器，期间全部卡哑。开启后按 SIM 身份
	//     （IMSI/ICCID）自动把设备接回原来的卡，只碰空闲串口。
	autoDetectService := service.NewAutoDetectService(logger, deviceManager, appConfig.Serial.AutoDetect)
	deviceManager.SetAutoDetectService(autoDetectService)
	if appConfig.Serial.AutoDetect.Enabled {
		autoDetectService.Restore()
	}
	autoDetectHandler := handler.NewAutoDetectHandler(logger, deviceManager)

	// 7. 初始化定时任务服务
	schedulerService := service.NewSchedulerService(
		logger,
		db,
		deviceManager,
		textMessageService,
	)
	deviceManager.SetScheduledTaskStatusUpdater(schedulerService.UpdateLastRunStatusByMsgId)

	// 8. 初始化口令服务（数据库存储，config.yaml 的 Users 仅作首次种子）
	credentialService, err := service.NewCredentialService(logger, db, appConfig.Users)
	if err != nil {
		logger.Error("初始化口令服务失败", zap.Error(err))
		return err
	}

	// 9. 初始化 OIDC 和 Account Service
	oidcService := service.NewOIDCService(logger, &appConfig)
	accountService := service.NewAccountService(logger, oidcService, &appConfig)
	accountService.SetCredentialService(credentialService)

	// 10. 初始化 Handler
	authHandler := handler.NewAuthHandler(logger, accountService)
	// 短信重置密码：凭「已登录会话 + 手机收到短信」下发新口令
	passwordResetService := service.NewPasswordResetService(logger, credentialService, deviceManager, propertyService)
	credentialHandler := handler.NewCredentialHandler(logger, accountService, passwordResetService)

	// 11. 开放接口（AK/SK 签名）
	apiKeyService, err := service.NewAPIKeyService(logger, db, appConfig.JWT.Secret, historySecrets...)
	if err != nil {
		logger.Error("初始化开放接口鉴权失败", zap.Error(err))
		return err
	}
	templateService := service.NewTemplateService(logger, db)
	openAPIService := service.NewOpenAPIService(logger, db, deviceManager, templateService)
	openAPIHandler := handler.NewOpenAPIHandler(logger, apiKeyService, openAPIService, templateService)
	openAPIAdminHandler := handler.NewOpenAPIAdminHandler(logger, apiKeyService, templateService, openAPIService)
	propertyHandler := handler.NewPropertyHandler(logger, propertyService, notifier)
	// 会话已读位点：客户端接口与管理端（网页）接口共用同一份服务与同一张表。
	// 必须建在 TextMessageHandler 之前——管理端的「标记已读」直接走它。
	conversationCursorService := service.NewConversationCursorService(logger, db)
	textMessageHandler := handler.NewTextMessageHandler(logger, textMessageService, textMessageRepo, conversationCursorService)
	serialHandler := handler.NewSerialHandler(logger, deviceManager) // 改为传入 deviceManager
	scheduledTaskHandler := handler.NewScheduledTaskHandler(logger, schedulerService)

	// 设备自检：只读比对「宿主机 by-path ↔ 容器 /dev ↔ config.yaml」，
	// 用来替代「加卡后必须人肉 docker exec 排查」的流程。
	selfCheckService := service.NewSelfCheckService(logger)
	selfCheckHandler := handler.NewSelfCheckHandler(logger, deviceManager, selfCheckService)

	// 模组探测（L1）：真的打开串口发一次 get_status，用来给未配置的新卡定位 AT 口。
	// 复用 SelfCheckService 的扫描能力（不重复实现 by-path ↔ /dev 的比对），
	// 但探测路径完全独立，不影响已连接设备的收发。
	probeService := service.NewProbeService(logger, selfCheckService, deviceManager)
	probeHandler := handler.NewProbeHandler(logger, probeService)

	// 备份与恢复：整库（7 张表）+ config.yaml 的 App 段导出/导入。
	// 用 sqlite 的 VACUUM INTO 做一致性快照，恢复走 ATTACH + 单事务，失败自动回滚。
	backupService := service.NewBackupService(logger, db, configPath)
	backupHandler := handler.NewBackupHandler(logger, backupService, accountService, propertyService)

	// 定时备份 + 远端存储（S3 / WebDAV）。
	// 凭据用 JWT Secret 派生的 AES 密钥加密后存 properties 表——
	// 那张表会进备份包，明文等于把对象存储钥匙一起备份出去。
	secretBox, err := service.NewSecretBox(appConfig.JWT.Secret, historySecrets...)
	if err != nil {
		logger.Error("初始化备份凭据加密器失败", zap.Error(err))
		return err
	}
	backupScheduleService := service.NewBackupScheduleService(logger, backupService, propertyService, secretBox)

	// 凭据密文自愈：JWT Secret 换过时，把旧密钥加密的密文（api_keys.secret_enc、
	// backup_schedule 的 secretEnc/passwordEnc）用当前密钥重新加密写回；
	// 全部成功则把旧密钥从 keyring 剪掉。失败只告警，不阻断启动。
	if err := service.NewCredMigration(logger, db, propertyService, apiKeyService, secretBox, keyring).Run(ctx); err != nil {
		logger.Warn("凭据密文自愈迁移异常（不阻断启动）", zap.Error(err))
	}
	backupScheduleHandler := handler.NewBackupScheduleHandler(logger, backupScheduleService, accountService)

	// 安卓客户端接入：注册码（一次性闸门）→ 设备（ECDSA 公钥）→ 签名验签。
	// 客户端不用 AK/SK：私钥留在 Android Keystore 里提不出来，比下发 secret 更硬。
	clientDeviceRepo := repo.NewClientDeviceRepo(db)
	registerCodeRepo := repo.NewRegisterCodeRepo(db)
	registerCodeService := service.NewRegisterCodeService(logger, registerCodeRepo)
	clientDeviceService := service.NewClientDeviceService(logger, db, clientDeviceRepo, registerCodeRepo)
	clientAuthService := service.NewClientAuthService(logger, clientDeviceRepo)
	// 客户端发短信：复用同一套串口发送、模板渲染与手机号限流，
	// 只是审计与每分钟限流的维度换成「哪台客户端」。
	clientMessageService := service.NewClientMessageService(logger, db, deviceManager, templateService, textMessageService)

	// 客户端实时通道（SSE）。挂在 TextMessageService 的输出侧：
	// 所有短信写入都经过它，一个 hook 点覆盖收信、发信、补发三条路径。
	eventHub := service.NewEventHub(logger)
	textMessageService.SetPublisher(eventHub)
	clientAdminHandler := handler.NewClientAdminHandler(logger, registerCodeService, clientDeviceService)
	clientAPIHandler := handler.NewClientAPIHandler(logger, clientDeviceService, clientMessageService,
		conversationCursorService, eventHub, templateService, accountService)

	// 系统日志查看：只读文件，路径来自 config.yaml 的 log.filename。
	// 不做内存缓存——重启即丢的日志在最需要它的时候恰好没有。
	logService := service.NewLogService(configPath, logger)
	logHandler := handler.NewLogHandler(logger, logService)

	handlers := &Handlers{
		Auth:           authHandler,
		Credential:     credentialHandler,
		OpenAPI:        openAPIHandler,
		OpenAPIAdmin:   openAPIAdminHandler,
		Property:       propertyHandler,
		TextMessage:    textMessageHandler,
		Serial:         serialHandler,
		ScheduledTask:  scheduledTaskHandler,
		SelfCheck:      selfCheckHandler,
		Probe:          probeHandler,
		AutoDetect:     autoDetectHandler,
		Backup:         backupHandler,
		BackupSchedule: backupScheduleHandler,
		Log:            logHandler,
		ClientAdmin:    clientAdminHandler,
		ClientAPI:      clientAPIHandler,
		ClientAuth:     middleware.ClientAuth(clientAuthService),
		ClientUserAuth: middleware.ClientUserAuth(appConfig.JWT.Secret, appConfig.OpenAPI.RequireLogin, logger),
	}

	// 10. 设置 API 路由
	setupApi(app, handlers, &appConfig, logger)

	// 10.1 开放接口独立端口（App.OpenAPI.ListenAddr 为空则跳过，行为同旧版本）
	startOpenAPIListener(appConfig.OpenAPI, handlers, logger)

	// 11. 启动后台服务
	background := context.Background()
	// 启动所有设备服务
	go deviceManager.StartAll()

	// 启动串口自动发现（关闭时不占用任何资源）
	if appConfig.Serial.AutoDetect.Enabled {
		adCtx, cancelAutoDetect := context.WithCancel(background)
		_ = cancelAutoDetect // 生命周期跟随进程
		go autoDetectService.Run(adCtx)
		logger.Info("串口自动发现已启用",
			zap.Bool("probe", appConfig.Serial.AutoDetect.Probe == nil || *appConfig.Serial.AutoDetect.Probe))
	}

	// 启动时跑一次设备自检：把「宿主机有卡、config.yaml 没配对」直接写进日志，
	// 省掉事后人肉 docker exec 排查。
	// 只做只读扫描（不打开串口），因此不会和在跑的收发改抢设备。
	go func() {
		configs := deviceManager.GetAllDeviceConfigs()
		report := selfCheckService.Run(configs)
		for _, it := range report.Items {
			if it.Level == "warn" || it.Level == "error" {
				logger.Warn("设备自检发现问题",
					zap.String("code", it.Code),
					zap.String("message", it.Message),
					zap.String("next_step", it.NextStep))
			}
		}
		if report.UnconfiguredCount > 0 {
			logger.Warn("存在未配置的串口模组（宿主机有、config.yaml 里没有）",
				zap.Int("count", report.UnconfiguredCount))
		}
	}()

	// 启动定时任务服务
	if err := schedulerService.Start(background); err != nil {
		logger.Error("启动定时任务服务失败", zap.Error(err))
	} else {
		logger.Info("定时任务服务启动成功")
	}

	// 启动定时备份调度器（配置里 enabled=false 时只挂空计划）
	backupScheduleService.Start(background)

	// 记录启动信息
	deviceIDs := deviceManager.GetAllDeviceIDs()
	logger.Info("应用启动完成",
		zap.Strings("devices", deviceIDs),
		zap.Int("device_count", len(deviceIDs)))

	return nil
}

// setDefaultConfig 设置默认配置
func setDefaultConfig(appConfig *config.AppConfig, logger *zap.Logger) {
	// JWT 默认值
	//
	// ⚠️ 这里刻意**不再**用随机 UUID 兜底：JWT Secret 同时是 AK/SK 密文的派生源
	// （service.NewAPIKeyService），每次重启换一个值会让库里所有 SecretEnc 永久解不开。
	// 空值由 ensureJWTSecret 生成一次并落到 ./data/.jwt_secret 复用。
	if appConfig.JWT.ExpiresHours == 0 {
		appConfig.JWT.ExpiresHours = 168 // 7天
	}
}

// autoMigrate 数据库迁移
func autoMigrate(db *gorm.DB) error {
	return db.AutoMigrate(
		&models.Property{},
		&models.TextMessage{},
		&models.ScheduledTask{},
		&models.UserCredential{},
		&models.APIKey{},
		&models.SMSTemplate{},
		&models.APISendLog{},
		&models.ClientDevice{},
		&models.RegisterCode{},
		&models.ConversationReadCursor{},
	)
}

// registerClientRoutes 挂安卓客户端接口。
//
// 注册接口必须免认证——它是全系统唯一的无凭证入口，凭一次性注册码换取设备身份。
// 其余接口统一走 ECDSA 验签，用子 group 显式隔离，避免「一个 Group 挂到底」
// 把免认证接口和受保护接口混在同一层中间件里（漏挂一次就是洞）。
func registerClientRoutes(g *echo.Group, handlers *Handlers, userAuth echo.MiddlewareFunc) {
	// 唯一免签名入口：凭一次性注册码换设备身份。
	g.POST("/register", handlers.ClientAPI.Register)

	// 第一层：设备签名。以下全部要求 ES256 签名。
	authed := g.Group("", handlers.ClientAuth)

	// 登录只要设备签名、**不要**登录态 —— 否则永远登不上（鸡生蛋）。
	authed.POST("/login", handlers.ClientAPI.Login)

	// 第二层：账号登录态。是否强制由 App.OpenAPI.RequireLogin 决定，
	// 默认 false（旧 App 没有登录页，一上来 401 会让已部署机器直接不可用）。
	user := authed.Group("", userAuth)

	user.GET("/me", handlers.ClientAPI.Me)
	user.GET("/devices", handlers.ClientAPI.ListSendDevices)
	user.GET("/templates", handlers.ClientAPI.ListTemplates)
	user.POST("/messages", handlers.ClientAPI.SendSMS)
	user.GET("/conversations", handlers.ClientAPI.ListConversations)
	user.GET("/conversations/:peer/messages", handlers.ClientAPI.ListConversationMessages)
	// 已读标记是 POST：它有副作用（写位点），不该被当成可缓存的读操作。
	user.POST("/conversations/:peer/read", handlers.ClientAPI.MarkConversationRead)
	user.POST("/conversations/read-all", handlers.ClientAPI.MarkAllConversationsRead)
	// 实时通道：SSE 长连接，认证只在建连时做一次（重连需要重新签名 + 新 nonce）。
	user.GET("/events", handlers.ClientAPI.Events)
}

// setupApi 设置API路由
func setupApi(app *orz.App, handlers *Handlers, appConfig *config.AppConfig, logger *zap.Logger) {
	e := app.GetEcho()

	// 请求体上限：本项目所有接口都是小 JSON（发信/模板/配置），
	// 64 KB 足够；不设限时大 body 会直接吃内存。
	//
	// ⚠️ 必须跳过 /api/backup/：备份包上传上限 512MB，被 64K 拦住会变成
	// 一个毫无线索的 413（甚至前端读不到 body 直接报网络错误）。
	e.Use(echomiddleware.BodyLimitWithConfig(echomiddleware.BodyLimitConfig{
		Skipper: func(c echo.Context) bool {
			return strings.HasPrefix(c.Request().RequestURI, "/api/backup/")
		},
		Limit: "64K",
	}))

	// 慢连接防护：只设读头部超时，避免影响正常的响应写出。
	if e.Server != nil {
		e.Server.ReadHeaderTimeout = 10 * time.Second
		e.Server.IdleTimeout = 60 * time.Second
	}

	// 前端缓存策略：index.html 绝不长缓存，assets/* 才长缓存。
	//
	// index.html 里引用的是带内容 hash 的 assets，本身没有版本号。浏览器一旦把它
	// 按启发式规则缓存住，刷新后跑的仍是旧前端 —— v1.11.1 上线后就是这样：
	// 页面照样显示「注册码 · 最近 50 条」，服务端明明已经是新接口。
	// 所以凡是被静态中间件接走的非 assets 路径（含 SPA 路由回退的 index.html）
	// 一律 no-store；/assets/index-<hash>.js 变了名字，放心 immutable 一年。
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			p := c.Request().URL.Path
			switch {
			case strings.HasPrefix(p, "/assets/"):
				c.Response().Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			case strings.HasPrefix(p, "/api"), strings.HasPrefix(p, "/client/"),
				strings.HasPrefix(p, "/openapi/"), strings.HasPrefix(p, "/health"):
				// 接口响应不设缓存头，交给各自 handler
			default:
				c.Response().Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
			}
			return next(c)
		}
	})

	e.Use(echomiddleware.StaticWithConfig(echomiddleware.StaticConfig{
		Skipper: func(c echo.Context) bool {
			// 不处理接口
			if strings.HasPrefix(c.Request().RequestURI, "/api") {
				return true
			}
			// ⚠️ 这里必须是 "/openapi/"，不能是 "/openapi"：
			// 前端有个 SPA 路由就叫 /openapi，若把裸路径也跳过静态中间件，
			// 它就拿不到 index.html 回退，直接 404（原 README 里的「已知问题」）。
			if strings.HasPrefix(c.Request().RequestURI, "/openapi/") {
				return true
			}
			// 客户端接口同理：GET /client/v1/me 若被 HTML5 回退接走，
			// 会返回 index.html(200)，handler 根本不执行——表现为「接口永远 200 但不是 JSON」。
			if strings.HasPrefix(c.Request().RequestURI, "/client/") {
				return true
			}
			if strings.HasPrefix(c.Request().RequestURI, "/health") {
				return true
			}
			return false
		},
		Index:      "index.html",
		HTML5:      true,
		Browse:     false,
		IgnoreBase: false,
		Filesystem: http.FS(web.Assets()),
	}))

	// 登录路由（不需要认证）
	e.POST("/api/login", handlers.Auth.Login)
	e.GET("/api/auth/config", handlers.Auth.GetAuthConfig)
	e.GET("/api/auth/oidc/url", handlers.Auth.GetOIDCAuthURL)
	e.POST("/api/auth/oidc/callback", handlers.Auth.OIDCCallback)

	// ===== 对外开放接口（AK/SK 签名认证，不走 JWT）=====
	openapi := e.Group("/openapi")
	openapi.POST("/v1/sms/send", handlers.OpenAPI.Send)
	openapi.GET("/v1/templates", handlers.OpenAPI.ListTemplates)

	// API 路由组（需要认证）
	api := e.Group("/api")
	api.Use(middleware.JWTMiddleware(appConfig.JWT.Secret, logger))

	// 当前用户 / 修改密码
	api.GET("/auth/me", handlers.Credential.Me)
	api.POST("/auth/password", handlers.Credential.ChangePassword)
	// 短信重置密码：安全手机号读写 + 触发重置
	api.GET("/auth/password-reset/phone", handlers.Credential.GetResetPhone)
	api.PUT("/auth/password-reset/phone", handlers.Credential.SetResetPhone)
	api.POST("/auth/password-reset/sms", handlers.Credential.ResetPasswordBySMS)

	// 开放接口管理（Key / 模板 / 调用日志）
	api.GET("/openapi/keys", handlers.OpenAPIAdmin.ListKeys)
	api.POST("/openapi/keys", handlers.OpenAPIAdmin.CreateKey)
	api.PUT("/openapi/keys/:id", handlers.OpenAPIAdmin.UpdateKey)
	api.DELETE("/openapi/keys/:id", handlers.OpenAPIAdmin.DeleteKey)
	api.POST("/openapi/keys/:id/reset-secret", handlers.OpenAPIAdmin.ResetSecret)

	api.GET("/openapi/templates", handlers.OpenAPIAdmin.ListTemplates)
	api.POST("/openapi/templates", handlers.OpenAPIAdmin.CreateTemplate)
	api.PUT("/openapi/templates/:id", handlers.OpenAPIAdmin.UpdateTemplate)
	api.DELETE("/openapi/templates/:id", handlers.OpenAPIAdmin.DeleteTemplate)

	api.GET("/openapi/logs", handlers.OpenAPIAdmin.ListSendLogs)

	// 系统日志在线查看（只读）：zap 落盘的文本日志，按级别/关键字过滤
	api.GET("/logs", handlers.Log.List)
	api.GET("/logs/download", handlers.Log.Download)

	// Version
	api.GET("/version", func(c echo.Context) error {
		return c.JSON(http.StatusOK, echo.Map{
			"version": version.GetVersion(),
		})
	})

	// Property API
	api.GET("/properties/:id", handlers.Property.GetProperty)
	api.PUT("/properties/:id", handlers.Property.SetProperty)
	api.POST("/notifications/:type/test", handlers.Property.TestNotificationChannel)

	// TextMessage API
	api.GET("/messages/stats", handlers.TextMessage.GetStats)
	api.GET("/messages/conversations", handlers.TextMessage.GetConversations)
	api.GET("/messages/conversations/:peer/messages", handlers.TextMessage.GetConversationMessages)
	api.DELETE("/messages/conversations/:peer", handlers.TextMessage.DeleteConversation)
	// 已读位点：网页端「打开会话即已读」/「全部已读」写的就是这两个口。
	// POST 而非 GET——它有副作用（推进位点），不该被当成可缓存的读操作。
	// 段数不同（read-all 是 /conversations/read-all，单会话是 /conversations/:peer/read），
	// Echo 的路由树不会把 read-all 当成 :peer。
	api.POST("/messages/conversations/read-all", handlers.TextMessage.MarkAllRead)
	api.POST("/messages/conversations/:peer/read", handlers.TextMessage.MarkConversationRead)
	api.DELETE("/messages/:id", handlers.TextMessage.Delete)
	api.DELETE("/messages", handlers.TextMessage.Clear)

	// ClientDevice API (新增)
	api.GET("/devices", handlers.Serial.ListDevices)
	api.PUT("/devices/:id/name", handlers.Serial.RenameDevice) // 修改 SIM 卡显示名称
	// 手工补录本机号码：境外/漫游卡不写 SIM 卡 MSISDN 字段，读取必然为空
	api.PUT("/devices/:id/phone-number", handlers.Serial.SetDevicePhoneNumber)
	api.GET("/devices/:id/status", handlers.Serial.GetDeviceStatus)
	api.POST("/devices/:id/flymode", handlers.Serial.SetFlymode)
	api.POST("/devices/:id/reboot", handlers.Serial.RebootMcu)

	// Serial API (兼容旧API，支持 device_id 参数)
	api.POST("/serial/sms", handlers.Serial.SendSMS)
	api.GET("/serial/status", handlers.Serial.GetStatus) // 返回所有设备状态或单个（通过 device_id 参数）
	api.POST("/serial/flymode", handlers.Serial.SetFlymode)
	api.POST("/serial/reboot", handlers.Serial.RebootMcu)

	// 设备自检：只读比对「宿主机 by-path ↔ 容器 /dev ↔ config.yaml」，不打开任何串口
	api.GET("/serial/selfcheck", handlers.SelfCheck.Get)

	// 模组探测：给未配置的模组打开串口发一次 get_status，定位 AT 口
	// 失败结论走 200 + success=false，只有「拒绝探测/冷却/端口不存在」才用 4xx
	api.POST("/serial/probe", handlers.Probe.Probe)

	// 串口自动发现：状态 + 手动触发一次巡检
	api.GET("/serial/autodetect", handlers.AutoDetect.Get)
	api.POST("/serial/autodetect/scan", handlers.AutoDetect.Scan)

	// ScheduledTask API (RESTful)
	api.GET("/scheduled-tasks", handlers.ScheduledTask.List)
	api.GET("/scheduled-tasks/:id", handlers.ScheduledTask.Get)
	api.POST("/scheduled-tasks", handlers.ScheduledTask.Create)
	api.PUT("/scheduled-tasks/:id", handlers.ScheduledTask.Update)
	api.DELETE("/scheduled-tasks/:id", handlers.ScheduledTask.Delete)
	api.POST("/scheduled-tasks/:id/trigger", handlers.ScheduledTask.Trigger)

	// Backup API（备份与恢复）
	// 恢复是破坏性操作：后端要求二次输入当前账号密码（见 BackupHandler.Restore）
	api.GET("/backup/export", handlers.Backup.Export)
	api.POST("/backup/inspect", handlers.Backup.Inspect)
	api.POST("/backup/restore", handlers.Backup.Restore)
	api.GET("/backup/history", handlers.Backup.History)
	api.GET("/backup/history/:name", handlers.Backup.DownloadHistory)

	// Backup 定时备份 + 远端存储（S3 / WebDAV）
	api.GET("/backup/schedule", handlers.BackupSchedule.GetSchedule)
	api.PUT("/backup/schedule", handlers.BackupSchedule.SaveSchedule)
	api.POST("/backup/schedule/run", handlers.BackupSchedule.RunNow)
	api.POST("/backup/target/test", handlers.BackupSchedule.TestTarget)
	api.GET("/backup/runs", handlers.BackupSchedule.ListRuns)
	api.GET("/backup/remote", handlers.BackupSchedule.ListRemote)
	api.GET("/backup/remote/download", handlers.BackupSchedule.DownloadRemote)
	api.DELETE("/backup/remote", handlers.BackupSchedule.DeleteRemote)
	api.POST("/backup/remote/restore", handlers.BackupSchedule.RestoreRemote)

	// 安卓客户端接入 —— 管理端（JWT）：发注册码、看设备台账
	api.GET("/clients", handlers.ClientAdmin.ListDevices)
	api.DELETE("/clients/:id", handlers.ClientAdmin.DeleteDevice)
	api.POST("/clients/:id/revoke", handlers.ClientAdmin.RevokeDevice)
	api.GET("/clients/register-codes", handlers.ClientAdmin.ListRegisterCodes)
	api.POST("/clients/register-codes", handlers.ClientAdmin.CreateRegisterCode)
	api.DELETE("/clients/register-codes/:code", handlers.ClientAdmin.RevokeRegisterCode)

	// 安卓客户端接口（ECDSA 验签）。
	//
	// 默认在主端口也挂一份（历史行为：内网 curl/浏览器直连调试方便）。
	// 但主端口同时有管理台 SPA 和 /api/* 的 JWT 管理接口，两套权限共用一个入口，
	// 独立端口的隔离就只剩「只映射那个端口」这一层网络管控。
	// 想让隔离在应用层也成立，把 App.OpenAPI.ExposeClientOnMainPort 设成 false。
	if appConfig.OpenAPI.ExposeClientOnMainPort == nil || *appConfig.OpenAPI.ExposeClientOnMainPort {
		registerClientRoutes(e.Group("/client/v1"), handlers, handlers.ClientUserAuth)
	} else {
		logger.Info("主端口未挂载 /client/v1（ExposeClientOnMainPort=false）——客户端只能走独立端口")
	}

	// 健康检查接口（无需认证）
	e.GET("/health", func(c echo.Context) error {
		return c.JSON(200, map[string]string{
			"status": "ok",
		})
	})
}
