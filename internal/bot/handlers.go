package bot

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"AutoOpenTelegramPremium/internal/database"
	"AutoOpenTelegramPremium/internal/fragment"
	"AutoOpenTelegramPremium/internal/payment"
)

// Config 机器人配置
type Config struct {
	Token          string
	USDTAddress    string
	FragmentHash   string
	FragmentCookie string
	Mnemonic       string
	SupportURL     string
	AdminID        int64
	Price3M        float64
	Price6M        float64
	Price12M       float64
	Stock3M        int
	Stock6M        int
	Stock12M       int
}

// OrderDraft 用户订单草稿
type OrderDraft struct {
	Duration int
	Username string
}

// Handler 机器人处理器
type Handler struct {
	bot      *tgbotapi.BotAPI
	db       *database.DB
	fragment *fragment.Client
	verifier *payment.Verifier
	config   Config
	stopCh   chan struct{}

	// 状态机
	userStates map[int64]string    // telegramUserID → state
	orderDraft map[int64]OrderDraft // telegramUserID → 草稿
}

// NewHandler 创建处理器
func NewHandler(db *database.DB, config Config) (*Handler, error) {
	bot, err := tgbotapi.NewBotAPI(config.Token)
	if err != nil {
		return nil, fmt.Errorf("创建 Bot 失败: %w", err)
	}
	bot.Debug = false
	log.Printf("[Bot] 已授权: @%s\n", bot.Self.UserName)

	return &Handler{
		bot:        bot,
		db:         db,
		fragment:   fragment.NewClient(config.FragmentHash, config.FragmentCookie),
		verifier:   payment.NewVerifier(config.USDTAddress),
		config:     config,
		stopCh:     make(chan struct{}),
		userStates: make(map[int64]string),
		orderDraft: make(map[int64]OrderDraft),
	}, nil
}

// Start 启动机器人（阻塞）
func (h *Handler) Start() {
	// 恢复上次运行中卡住的订单（paid 自动重跑，processing 仅告警人工核查）
	h.recoverStuckOrders()

	go h.pollPayments()

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60
	updates := h.bot.GetUpdatesChan(u)

	log.Println("[Bot] 机器人已启动，等待消息...")

	for update := range updates {
		// 回调查询（内联键盘按钮）
		if update.CallbackQuery != nil {
			h.handleCallback(update.CallbackQuery)
			continue
		}

		// 文本消息
		if update.Message != nil && update.Message.From != nil {
			userID := update.Message.From.ID
			text := update.Message.Text
			log.Printf("[Bot] 收到消息: user=%d, text=%q, state=%q\n", userID, text, h.userStates[userID])

			// 底部菜单按钮（优先级最高）
			switch text {
			case "💰 充值":
				h.showMainMenu(update.Message.Chat.ID, userID)
				continue
			case "📊 查单":
				h.cmdStatus(update.Message)
				continue
			case "👤 客服":
				h.reply(update.Message, fmt.Sprintf("联系客服：%s", h.config.SupportURL))
				continue
			}

			// 命令处理（早于状态检查，避免 /start 被当作用户名）
			if update.Message.IsCommand() {
				delete(h.userStates, userID)
				delete(h.orderDraft, userID)
				h.handleCommand(update.Message)
				continue
			}

			// 检查是否在等待用户名输入
			if state, ok := h.userStates[userID]; ok && strings.HasPrefix(state, "awaiting_username") {
				h.handleUsernameInput(update.Message)
				continue
			}

			// 未知消息：提示用户
			h.reply(update.Message, "请发送 /start 打开主菜单，或点击下方「💰 充值」按钮。")
		}
	}
}

// Stop 停止机器人
func (h *Handler) Stop() {
	close(h.stopCh)
	h.bot.StopReceivingUpdates()
}

// recoverStuckOrders 启动时扫描 paid/processing 状态的订单
// paid: 已收款但未走 Fragment，安全自动重跑 fulfillOrder
// processing: 已在 Fragment 流程中，重跑有双开风险，仅告警人工处理
func (h *Handler) recoverStuckOrders() {
	orders, err := h.db.GetOrdersInFulfillment()
	if err != nil {
		log.Printf("[Bot] 扫描卡住订单失败: %v\n", err)
		return
	}
	if len(orders) == 0 {
		return
	}

	var paidCount, processingCount int
	var processingList []string
	for _, o := range orders {
		switch o.Status {
		case "paid":
			paidCount++
			log.Printf("[Recover] 自动重跑 paid 订单 #%s @%s %d月\n",
				o.OrderNo, o.TargetUsername, o.Duration)
			go h.fulfillOrder(o.OrderNo)
		case "processing":
			processingCount++
			processingList = append(processingList,
				fmt.Sprintf("#%s @%s %d月 (req_id=%s)",
					o.OrderNo, o.TargetUsername, o.Duration, o.FragmentReqID))
		}
	}

	log.Printf("[Bot] 恢复完成: paid=%d 已重跑, processing=%d 需人工核查\n",
		paidCount, processingCount)

	if processingCount > 0 {
		h.notifyAdmin(fmt.Sprintf(
			"⚠️ 启动时发现 %d 个 processing 状态订单，可能因上次中断未完成，请人工核查：\n%s",
			processingCount, strings.Join(processingList, "\n"),
		))
	}
	if paidCount > 0 {
		h.notifyAdmin(fmt.Sprintf("ℹ️ 启动时自动重跑了 %d 个 paid 状态订单", paidCount))
	}
}

// ====== 命令处理 ======

func (h *Handler) handleCommand(msg *tgbotapi.Message) {
	switch msg.Command() {
	case "start":
		h.showMainMenu(msg.Chat.ID, msg.From.ID)
	case "status":
		h.cmdStatus(msg)
	default:
		h.reply(msg, "未知命令。发送 /start 打开主菜单")
	}
}

// ====== 一级菜单 ======

func (h *Handler) showMainMenu(chatID int64, userID int64) {
	// 清除状态
	delete(h.userStates, userID)
	delete(h.orderDraft, userID)

	text := "🤖 *Telegram Premium 自动代开*\n\n请选择开通时长："

	inlineKb := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(
				fmt.Sprintf("🎉 3个月·%.0fU", h.config.Price3M), "menu:detail:3"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(
				fmt.Sprintf("🎉 6个月·%.0fU", h.config.Price6M), "menu:detail:6"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData(
				fmt.Sprintf("🎉 12个月·%.0fU", h.config.Price12M), "menu:detail:12"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonURL("👤 联系客服", h.config.SupportURL),
		),
	)

	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = "Markdown"
	msg.ReplyMarkup = inlineKb
	h.bot.Send(msg)
}

// ====== 二级菜单 ======

func (h *Handler) showDetail(callback *tgbotapi.CallbackQuery, duration int) {
	userID := callback.From.ID

	// 清除旧状态
	delete(h.userStates, userID)

	var price float64
	var stock int
	switch duration {
	case 3:
		price = h.config.Price3M
		stock = h.config.Stock3M
	case 6:
		price = h.config.Price6M
		stock = h.config.Stock6M
	case 12:
		price = h.config.Price12M
		stock = h.config.Stock12M
	}

	text := fmt.Sprintf(
		`✅ 您正在购买：🎉%d个月飞机会员~链接自助开通

💰 价格：*%.2f USDT*

🏢 库存：*%d*

❗️ 未使用过本店商品的，请先少量购买测试，以免造成不必要的争执！谢谢合作！`,
		duration, price, stock,
	)

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🛒 购买", fmt.Sprintf("menu:buy:%d", duration)),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("📖 使用说明", "menu:usage"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🏠 主菜单", "menu:main"),
			tgbotapi.NewInlineKeyboardButtonData("👤 联系客服", "menu:contact"),
		),
	)

	edit := tgbotapi.NewEditMessageTextAndMarkup(
		callback.Message.Chat.ID,
		callback.Message.MessageID,
		text,
		keyboard,
	)
	edit.ParseMode = "Markdown"
	h.bot.Send(edit)

	h.answerCallback(callback.ID, "")
}

// ====== 三级 — 购买流程 ======

func (h *Handler) startBuyFlow(userID int64, chatID int64, messageID int, duration int) {
	// 检查库存
	var stock int
	switch duration {
	case 3:
		stock = h.config.Stock3M
	case 6:
		stock = h.config.Stock6M
	case 12:
		stock = h.config.Stock12M
	}
	if stock <= 0 {
		text := fmt.Sprintf("😞 抱歉，%d个月会员暂时缺货，请联系客服或选择其他套餐。", duration)
		emptyKb := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("🏠 返回主菜单", "menu:main"),
			),
		)
		edit := tgbotapi.NewEditMessageTextAndMarkup(chatID, messageID, text, emptyKb)
		h.bot.Send(edit)
		return
	}

	h.userStates[userID] = fmt.Sprintf("awaiting_username_%dM", duration)

	text := fmt.Sprintf(
		`📝 请输入要开通的 Telegram 用户名

⚠️ 注意：
• 不需要输入 @ 符号
• 确保用户名正确（开通后无法退款）
• 对方需*未开通*过 Premium`,
	)

	msg := tgbotapi.NewMessage(chatID, text)
	msg.ParseMode = "Markdown"
	h.bot.Send(msg)
}

func (h *Handler) handleUsernameInput(msg *tgbotapi.Message) {
	userID := msg.From.ID
	state := h.userStates[userID]
	log.Printf("[Input] 处理用户名: user=%d, text=%q, state=%q\n", userID, msg.Text, state)

	var duration int
	switch state {
	case "awaiting_username_3M":
		duration = 3
	case "awaiting_username_6M":
		duration = 6
	case "awaiting_username_12M":
		duration = 12
	default:
		log.Printf("[Input] 未知状态: user=%d, state=%q\n", userID, state)
		delete(h.userStates, userID)
		h.reply(msg, "⚠️ 会话已过期，请发送 /start 重新开始")
		return
	}

	username := strings.TrimSpace(msg.Text)
	username = strings.TrimPrefix(username, "@")
	log.Printf("[Input] 解析用户名=%q, len=%d\n", username, len(username))

	if username == "" || len(username) < 5 || len(username) > 32 ||
		!isValidUsername(username) {
		log.Printf("[Input] 用户名校验失败: %q (len=%d)\n", username, len(username))
		h.reply(msg, "❌ 请输入有效的 Telegram 用户名（5-32位字母/数字/下划线，不带 @）")
		return
	}

	// 防重复下单
	recent, err := h.db.GetUserRecentOrder(userID, 10)
	log.Printf("[Input] 检查重复订单: err=%v, recent=%v\n", err, recent)
	if recent != nil {
		log.Printf("[Input] 阻止重复下单: user=%d, existing=#%s\n", userID, recent.OrderNo)
		h.reply(msg, fmt.Sprintf("⚠️ 你已有进行中的订单 #%s\n请等待 %s 前完成或过期后再下单，或联系客服取消",
			recent.OrderNo, recent.CreatedAt.Add(10*time.Minute).Format("15:04")))
		delete(h.userStates, userID)
		return
	}

	// 保存草稿
	h.orderDraft[userID] = OrderDraft{Duration: duration, Username: username}
	delete(h.userStates, userID)
	log.Printf("[Input] 保存草稿: user=%d, duration=%d, username=%q\n", userID, duration, username)

	// 显示确认信息
	var price float64
	var stock int
	switch duration {
	case 3:
		price = h.config.Price3M
		stock = h.config.Stock3M
	case 6:
		price = h.config.Price6M
		stock = h.config.Stock6M
	case 12:
		price = h.config.Price12M
		stock = h.config.Stock12M
	}

	// 转义 Markdown 特殊字符（用户名中的 _ * [ ] 等）
	safeUsername := escapeMarkdown(username)

	text := fmt.Sprintf(
		"📋 *订单确认*\n\n"+
			"👤 开通用户：@%s\n"+
			"📅 时长：*%d 个月*\n"+
			"💰 金额：*%.2f USDT*\n"+
			"🏢 库存：%d\n\n"+
			"━━━━━━━━━━━━━━\n"+
			"⚠️ *重要提示*\n\n"+
			"• 转账金额必须精确到*小数点后三位*\n"+
			"• 系统通过金额后三位自动识别订单\n"+
			"• 金额错误将无法自动到账\n"+
			"• 未使用过本店商品请先少量测试\n\n"+
			"请确认信息无误后点击「确认下单」",
		safeUsername, duration, price, stock,
	)

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("✅ 确认下单", fmt.Sprintf("menu:confirm:%d", duration)),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("❌ 取消", "menu:cancel"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🏠 返回主菜单", "menu:main"),
		),
	)

	reply := tgbotapi.NewMessage(msg.Chat.ID, text)
	reply.ParseMode = "Markdown"
	reply.ReplyMarkup = keyboard
	sent, err := h.bot.Send(reply)
	if err != nil {
		log.Printf("[Input] ❌ 发送确认消息失败: %v\n", err)
		h.reply(msg, "⚠️ 系统异常，请稍后重试。发送 /start 重新开始")
	} else {
		log.Printf("[Input] ✅ 确认消息已发送: msgID=%d, chatID=%d\n", sent.MessageID, sent.Chat.ID)
	}
}

// ====== 回调处理 ======

func (h *Handler) handleCallback(callback *tgbotapi.CallbackQuery) {
	data := callback.Data
	userID := callback.From.ID

	switch {
	case data == "menu:main", data == "menu:recharge":
		h.showMainMenu(callback.Message.Chat.ID, userID)
		h.answerCallback(callback.ID, "")

	case data == "menu:contact":
		h.answerCallback(callback.ID, "")
		h.reply(callback.Message, fmt.Sprintf("联系客服：%s", h.config.SupportURL))

	case data == "menu:usage":
		h.showUsage(callback)
		h.answerCallback(callback.ID, "")

	case data == "menu:cancel":
		delete(h.userStates, userID)
		delete(h.orderDraft, userID)
		h.showMainMenu(callback.Message.Chat.ID, userID)
		h.answerCallback(callback.ID, "已取消")

	// 二级菜单：查看详情
	case strings.HasPrefix(data, "menu:detail:"):
		duration := parseMenuInt(data, "menu:detail:")
		if duration > 0 {
			h.showDetail(callback, duration)
		} else {
			h.answerCallback(callback.ID, "参数错误")
		}

	// 进入购买流程
	case strings.HasPrefix(data, "menu:buy:"):
		duration := parseMenuInt(data, "menu:buy:")
		if duration > 0 {
			h.startBuyFlow(userID, callback.Message.Chat.ID, callback.Message.MessageID, duration)
			h.answerCallback(callback.ID, "")
		} else {
			h.answerCallback(callback.ID, "参数错误")
		}

	// 确认下单
	case strings.HasPrefix(data, "menu:confirm:"):
		h.confirmOrder(callback)

	// 查询订单状态
	case data == "menu:status":
		h.showStatusInline(callback)

	default:
		h.answerCallback(callback.ID, "未知操作")
	}
}

func (h *Handler) confirmOrder(callback *tgbotapi.CallbackQuery) {
	userID := callback.From.ID
	draft, ok := h.orderDraft[userID]
	if !ok {
		h.answerCallback(callback.ID, "订单已过期，请重新下单")
		h.showMainMenu(callback.Message.Chat.ID, userID)
		return
	}

	var price float64
	switch draft.Duration {
	case 3:
		price = h.config.Price3M
	case 6:
		price = h.config.Price6M
	case 12:
		price = h.config.Price12M
	}

	// 创建订单
	order, err := h.db.CreateOrder(userID, callback.From.UserName, draft.Username, draft.Duration, price)
	if err != nil {
		log.Printf("[Bot] 创建订单失败: %v\n", err)
		h.answerCallback(callback.ID, "创建订单失败，请稍后重试")
		return
	}

	// 清除草稿和状态
	delete(h.orderDraft, userID)
	delete(h.userStates, userID)

	payAmount := payment.GeneratePayAmount(price, order.OrderNo)
	safeUsername := escapeMarkdown(draft.Username)

	text := fmt.Sprintf(
		"📦 *订单已创建*\n\n"+
			"🔢 订单号：`#%s`\n"+
			"👤 开通用户：@%s\n"+
			"📅 时长：*%d 个月*\n"+
			"💰 金额：*%.3f USDT*\n\n"+
			"━━━━━━━━━━━━━━\n"+
			"💳 请向以下地址转账：\n\n"+
			"`%s`\n\n"+
			"━━━━━━━━━━━━━━\n"+
			"⚠️ *必须转账 %.3f USDT*\n"+
			"系统通过金额后三位 `%s` 识别订单。\n"+
			"转错金额将无法自动到账！\n\n"+
			"✅ 支付后自动检测，无需联系客服\n"+
			"⏰ 订单有效期：10 分钟\n"+
			"📊 发送 /status 查询订单状态",
		order.OrderNo,
		safeUsername,
		draft.Duration,
		payAmount,
		h.config.USDTAddress,
		payAmount,
		order.OrderNo,
	)

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("📊 查询订单状态", "menu:status"),
			tgbotapi.NewInlineKeyboardButtonData("💰 充值", "menu:recharge"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🏠 返回主菜单", "menu:main"),
		),
	)

	edit := tgbotapi.NewEditMessageTextAndMarkup(
		callback.Message.Chat.ID,
		callback.Message.MessageID,
		text,
		keyboard,
	)
	edit.ParseMode = "Markdown"
	sent, err := h.bot.Send(edit)
	if err != nil {
		log.Printf("[Bot] ❌ 发送订单消息失败: %v\n", err)
		fallback := tgbotapi.NewMessage(callback.Message.Chat.ID, fmt.Sprintf(
			"📦 订单已创建 #%s\n👤 开通用户：@%s\n📅 时长：%d 个月\n💰 转账金额：%.3f USDT\n💳 收款地址：\n%s\n\n⚠️ 必须精确转账 %.3f USDT\n⏰ 有效期 10 分钟",
			order.OrderNo, draft.Username, draft.Duration,
			payAmount, h.config.USDTAddress, payAmount,
		))
		h.bot.Send(fallback)
	} else {
		log.Printf("[Bot] ✅ 订单消息已发送: msgID=%d\n", sent.MessageID)
	}

	h.answerCallback(callback.ID, "下单成功！请按金额转账")
}

func (h *Handler) showUsage(callback *tgbotapi.CallbackQuery) {
	text := `📖 *使用说明*

1️⃣ 选择套餐并点击「购买」
2️⃣ 输入要开通的 Telegram 用户名
3️⃣ 确认订单后按显示的*精确金额*转账 USDT
4️⃣ 系统自动检测到账并开通 Premium

⚠️ 转账金额的小数点*后三位*为订单识别码，务必精确！
💡 首次使用请先小额测试
🕐 订单有效期为 10 分钟`

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🔙 返回", "menu:main"),
		),
	)

	edit := tgbotapi.NewEditMessageTextAndMarkup(
		callback.Message.Chat.ID,
		callback.Message.MessageID,
		text,
		keyboard,
	)
	edit.ParseMode = "Markdown"
	h.bot.Send(edit)
}

func (h *Handler) showStatusInline(callback *tgbotapi.CallbackQuery) {
	order, err := h.db.GetUserRecentOrder(callback.From.ID, 60)
	if err != nil || order == nil {
		h.answerCallback(callback.ID, "📭 暂无进行中的订单")
		return
	}

	statusText := map[string]string{
		"pending":    "⏳ 等待付款",
		"paid":       "✅ 已付款，处理中",
		"processing": "🔄 正在开通中...",
		"completed":  "🎉 已开通完成",
		"failed":     "❌ 开通失败",
	}[order.Status]

	text := fmt.Sprintf(
		`📊 订单状态

🔢 订单号：`+"`#%s`"+`
👤 开通：@%s
📅 时长：%d 个月
💰 金额：%.3f USDT
📌 状态：%s`,
		order.OrderNo, escapeMarkdown(order.TargetUsername), order.Duration,
		order.PayAmount, statusText,
	)

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🏠 返回主菜单", "menu:main"),
		),
	)

	edit := tgbotapi.NewEditMessageTextAndMarkup(
		callback.Message.Chat.ID,
		callback.Message.MessageID,
		text,
		keyboard,
	)
	edit.ParseMode = "Markdown"
	h.bot.Send(edit)

	h.answerCallback(callback.ID, "")
}

// ====== 兼容旧命令 ======

func (h *Handler) cmdStatus(msg *tgbotapi.Message) {
	order, err := h.db.GetUserRecentOrder(msg.From.ID, 60)
	if err != nil || order == nil {
		h.reply(msg, "📭 暂无进行中的订单。\n发送 /start 查看菜单")
		return
	}

	statusText := map[string]string{
		"pending":    "⏳ 等待付款",
		"paid":       "✅ 已付款，处理中",
		"processing": "🔄 正在开通中...",
		"completed":  "🎉 已开通完成",
		"failed":     "❌ 开通失败",
	}[order.Status]

	text := fmt.Sprintf(
		`📊 订单状态

🔢 订单号：`+"`#%s`"+`
👤 开通：@%s
📅 时长：%d 个月
💰 金额：%.3f USDT
📌 状态：%s`,
		order.OrderNo, escapeMarkdown(order.TargetUsername), order.Duration,
		order.PayAmount, statusText,
	)

	msg2 := tgbotapi.NewMessage(msg.Chat.ID, text)
	msg2.ParseMode = "Markdown"
	h.bot.Send(msg2)
}

// ====== 工具方法 ======

func (h *Handler) reply(msg *tgbotapi.Message, text string) {
	m := tgbotapi.NewMessage(msg.Chat.ID, text)
	h.bot.Send(m)
}

func (h *Handler) answerCallback(id string, text string) {
	callback := tgbotapi.NewCallback(id, text)
	h.bot.Request(callback)
}

// escapeMarkdown 转义 Telegram Markdown(V1) 特殊字符：_ * ` [
// 用于用户名等用户输入，防止解析异常导致消息被静默丢弃
func escapeMarkdown(s string) string {
	replacer := strings.NewReplacer(
		"_", "\\_",
		"*", "\\*",
		"`", "\\`",
		"[", "\\[",
	)
	return replacer.Replace(s)
}

// isValidUsername 校验 Telegram 用户名格式：字母开头，字母/数字/下划线，无连续或首尾下划线
func isValidUsername(s string) bool {
	if len(s) < 5 || len(s) > 32 {
		return false
	}
	prevUnderscore := false
	for i, r := range s {
		if r == '_' {
			if i == 0 || prevUnderscore {
				return false
			}
			prevUnderscore = true
			continue
		}
		prevUnderscore = false
		if i == 0 && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return false
		}
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_') {
			return false
		}
	}
	return s[len(s)-1] != '_'
}

func parseMenuInt(data string, prefix string) int {
	s := strings.TrimPrefix(data, prefix)
	n := 0
	fmt.Sscanf(s, "%d", &n)
	return n
}

// ====== 支付轮询 ======

func (h *Handler) pollPayments() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	var lastTimestamp int64

	for {
		select {
		case <-h.stopCh:
			return
		case <-ticker.C:
			// recover 放在单次执行里，panic 后依然能继续轮询
			func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("[Payment] ⚠️ checkPayments panic 恢复: %v\n", r)
					}
				}()
				h.checkPayments(&lastTimestamp)
			}()
		}
	}
}

func (h *Handler) checkPayments(lastTimestamp *int64) {
	orders, err := h.db.GetPendingOrders()
	if err != nil {
		log.Printf("[Payment] 获取待付款订单失败: %v\n", err)
		return
	}
	if len(orders) == 0 {
		return
	}

	amountMap := make(map[float64]string)
	for _, o := range orders {
		amountMap[o.PayAmount] = o.OrderNo
	}

	since := *lastTimestamp
	if since == 0 {
		// 首次或重启：从最早未支付订单的创建时间向前多回溯 1 分钟
		// 避免只回溯 5 分钟造成的窗口漏收
		oldest := orders[0].CreatedAt.Add(-1 * time.Minute).UnixMilli()
		fallback := time.Now().Add(-15 * time.Minute).UnixMilli()
		if oldest < fallback {
			since = oldest
		} else {
			since = fallback
		}
	}

	transfers, err := h.verifier.PollTransfers(since)
	if err != nil {
		log.Printf("[Payment] 查询转账失败: %v\n", err)
		return
	}

	if len(transfers) > 0 {
		last := transfers[len(transfers)-1].BlockTimestamp
		if last > *lastTimestamp {
			*lastTimestamp = last + 1
		}
	}

	matched := payment.MatchOrder(transfers, amountMap)
	for _, m := range matched {
		h.processPayment(m)
	}
}

func (h *Handler) processPayment(vp payment.VerifiedPayment) {
	processed, err := h.db.IsTxHashProcessed(vp.TxHash)
	if err != nil {
		log.Printf("[Bot] 查重复交易失败: %v\n", err)
		return
	}
	if processed {
		return
	}

	log.Printf("[Bot] 🎯 检测到付款: 订单 #%s, %.3f USDT, tx: %s\n",
		vp.OrderNo, vp.PayAmount, vp.TxHash[:16])

	if err := h.db.MarkPaid(vp.OrderNo, vp.TxHash); err != nil {
		log.Printf("[Bot] 标记已付款失败: %v\n", err)
		h.notifyAdmin(fmt.Sprintf("⚠️ 标记已付款失败: 订单 #%s, tx: %s, err: %v", vp.OrderNo, vp.TxHash, err))
		return
	}

	if err := h.db.RecordPayment(vp.OrderNo, vp.TxHash, vp.FromAddress, vp.PayAmount,
		time.Now().UnixMilli()); err != nil {
		// 记录失败不阻断履约，但需要告警，否则下一轮 IsTxHashProcessed 判断会失效
		log.Printf("[Bot] ⚠️ 落库 payments 失败: %v\n", err)
		h.notifyAdmin(fmt.Sprintf("⚠️ 记录付款失败（去重可能失效）: 订单 #%s, tx: %s, err: %v",
			vp.OrderNo, vp.TxHash, err))
	}

	go h.fulfillOrder(vp.OrderNo)
}

func (h *Handler) fulfillOrder(orderNo string) {
	log.Printf("[Fulfill] 开始处理订单 #%s\n", orderNo)

	order, err := h.db.GetOrderByNo(orderNo)
	if err != nil || order == nil {
		log.Printf("[Fulfill] 获取订单失败: %v\n", err)
		h.db.MarkFailed(orderNo)
		h.notifyAdmin(fmt.Sprintf("❌ 获取订单失败: #%s, err: %v", orderNo, err))
		return
	}

	safeUsername := escapeMarkdown(order.TargetUsername)

	h.notifyUser(order.TelegramUserID, fmt.Sprintf(
		"✅ 订单 #%s 已收到付款，正在为你开通 @%s %d个月 Premium...",
		orderNo, safeUsername, order.Duration,
	))

	recipient, err := h.fragment.SearchRecipient(order.TargetUsername)
	if err != nil {
		if h.handleCookieExpired(err, orderNo, order) {
			return
		}
		log.Printf("[Fulfill] 搜索用户失败: %v\n", err)
		h.db.MarkFailed(orderNo)
		h.notifyAdmin(fmt.Sprintf("❌ 搜索用户失败: #%s @%s, err: %v", orderNo, order.TargetUsername, err))
		h.notifyUser(order.TelegramUserID, fmt.Sprintf(
			"❌ 订单 #%s 开通失败：找不到用户 @%s\n请联系客服处理",
			orderNo, safeUsername,
		))
		return
	}

	reqID, err := h.fragment.InitGiftRequest(recipient, order.Duration)
	if err != nil {
		if h.handleCookieExpired(err, orderNo, order) {
			return
		}
		log.Printf("[Fulfill] 初始化请求失败: %v\n", err)
		h.db.MarkFailed(orderNo)
		h.notifyAdmin(fmt.Sprintf("❌ 初始化请求失败: #%s, err: %v", orderNo, err))
		h.notifyUser(order.TelegramUserID, fmt.Sprintf(
			"❌ 订单 #%s 开通失败：初始化请求异常\n请联系客服处理",
			orderNo,
		))
		return
	}
	h.db.MarkProcessing(orderNo, reqID)

	expireTime, err := h.fragment.ConfirmOrder(reqID)
	if err != nil {
		if h.handleCookieExpired(err, orderNo, order) {
			return
		}
		log.Printf("[Fulfill] 确认订单失败: %v\n", err)
		h.db.MarkFailed(orderNo)
		h.notifyAdmin(fmt.Sprintf("❌ 确认订单失败: #%s, err: %v", orderNo, err))
		h.notifyUser(order.TelegramUserID, fmt.Sprintf(
			"❌ 订单 #%s 开通失败：确认订单异常\n请联系客服处理",
			orderNo,
		))
		return
	}
	log.Printf("[Fulfill] 订单 #%s 过期时间: %s\n", orderNo, expireTime.Format("2006-01-02 15:04:05"))

	ref, amount, err := h.fragment.GetPaymentInfo(reqID)
	if err != nil {
		if h.handleCookieExpired(err, orderNo, order) {
			return
		}
		log.Printf("[Fulfill] 获取支付信息失败: %v\n", err)
		h.db.MarkFailed(orderNo)
		h.notifyAdmin(fmt.Sprintf("❌ 获取支付信息失败: #%s, err: %v", orderNo, err))
		h.notifyUser(order.TelegramUserID, fmt.Sprintf(
			"❌ 订单 #%s 开通失败：获取支付信息异常\n请联系客服处理",
			orderNo,
		))
		return
	}

	log.Printf("[Fulfill] 执行 TON 支付: %s TON, ref: %s\n", amount, ref)
	txHash, err := fragment.ExecutePayment(h.config.Mnemonic,
		fmt.Sprintf("%d", order.Duration), amount, ref)
	if err != nil {
		log.Printf("[Fulfill] TON 支付失败: %v\n", err)
		h.db.MarkFailed(orderNo)
		h.notifyAdmin(fmt.Sprintf("❌ TON支付失败: #%s @%s %d月, err: %v", orderNo, order.TargetUsername, order.Duration, err))
		h.notifyUser(order.TelegramUserID, fmt.Sprintf(
			"❌ 订单 #%s TON支付失败，请联系客服处理\n错误：%v",
			orderNo, err,
		))
		return
	}

	h.db.MarkCompleted(orderNo, ref)
	log.Printf("[Fulfill] ✅ 订单 #%s 完成! TON tx: %s\n", orderNo, txHash)

	h.notifyUser(order.TelegramUserID, fmt.Sprintf(
		`🎉 开通成功！

🔢 订单号：`+"`#%s`"+`
👤 @%s
📅 %d 个月 Premium
💎 TON 交易：`+"`%s`"+`

✅ Premium 已送达，感谢购买！`,
		orderNo, safeUsername, order.Duration, txHash,
	))
}

// handleCookieExpired 判断错误是否 Cookie 过期。若是，保留订单状态（不 MarkFailed），紧急告警管理员并通知用户等待。返回 true 表示错误已处理，调用方应立即返回。
func (h *Handler) handleCookieExpired(err error, orderNo string, order *database.Order) bool {
	if !errors.Is(err, fragment.ErrCookieExpired) {
		return false
	}
	log.Printf("[Fulfill] 🚨 Cookie 过期，订单 #%s 保持当前状态待人工处理: %v\n", orderNo, err)
	h.notifyAdmin(fmt.Sprintf(
		"🚨🚨🚨 Fragment Cookie 已过期！\n订单 #%s 已收款但无法开通\n用户: @%s %d个月\n请立即更新 ResCookie 并重启服务",
		orderNo, order.TargetUsername, order.Duration,
	))
	h.notifyUser(order.TelegramUserID, fmt.Sprintf(
		"⏳ 订单 #%s 已收款，系统正在处理中，如超过 30 分钟未开通请联系客服",
		orderNo,
	))
	return true
}

func (h *Handler) notifyUser(telegramUserID int64, text string) {
	msg := tgbotapi.NewMessage(telegramUserID, text)
	msg.ParseMode = "Markdown"
	if _, err := h.bot.Send(msg); err != nil {
		log.Printf("[Bot] 通知用户 %d 失败: %v\n", telegramUserID, err)
	}
}

func (h *Handler) notifyAdmin(text string) {
	if h.config.AdminID == 0 {
		return
	}
	// 管理员通知不用 Markdown，避免错误信息里的下划线/星号触发解析失败导致消息丢失
	msg := tgbotapi.NewMessage(h.config.AdminID, text)
	if _, err := h.bot.Send(msg); err != nil {
		log.Printf("[Bot] 通知管理员失败: %v\n", err)
	}
}
