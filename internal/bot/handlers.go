package bot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"AutoOpenTelegramPremium/internal/database"
	"AutoOpenTelegramPremium/internal/fragment"
	"AutoOpenTelegramPremium/internal/payment"
)

// Config 机器人配置
type Config struct {
	Token               string
	USDTAddress         string
	FragmentHash        string
	FragmentCookie      string
	Mnemonic            string
	SupportURL          string
	AdminID             int64
	AdminNotifyBotToken string
	AdminNotifyChatID   int64
	Price3M             float64
	Price6M             float64
	Price12M            float64
	Stock3M             int
	Stock6M             int
	Stock12M            int
}

// PremiumDraft 代充订单草稿
type PremiumDraft struct {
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

	userStates   map[int64]string       // telegramUserID → state
	premiumDraft map[int64]PremiumDraft // telegramUserID → 代充草稿
}

func NewHandler(db *database.DB, config Config) (*Handler, error) {
	bot, err := tgbotapi.NewBotAPI(config.Token)
	if err != nil {
		return nil, fmt.Errorf("创建 Bot 失败: %w", err)
	}
	bot.Debug = false
	log.Printf("[Bot] 已授权: @%s\n", bot.Self.UserName)

	return &Handler{
		bot:          bot,
		db:           db,
		fragment:     fragment.NewClient(config.FragmentHash, config.FragmentCookie),
		verifier:     payment.NewVerifier(config.USDTAddress),
		config:       config,
		stopCh:       make(chan struct{}),
		userStates:   make(map[int64]string),
		premiumDraft: make(map[int64]PremiumDraft),
	}, nil
}

func (h *Handler) Start() {
	h.recoverStuckOrders()
	go h.pollDeposits()

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60
	updates := h.bot.GetUpdatesChan(u)

	log.Println("[Bot] 机器人已启动，等待消息...")

	for update := range updates {
		if update.CallbackQuery != nil {
			h.handleCallback(update.CallbackQuery)
			continue
		}

		if update.Message != nil && update.Message.From != nil {
			userID := update.Message.From.ID
			text := update.Message.Text
			log.Printf("[Bot] 收到消息: user=%d, text=%q, state=%q\n", userID, text, h.userStates[userID])

			// 底部菜单按钮
			switch text {
			case "🏠 开始菜单":
				h.showMainMenu(update.Message.Chat.ID, userID)
				continue
			case "👤 个人中心":
				h.showProfile(update.Message)
				continue
			case "💰 充值":
				h.startRechargeFlow(update.Message)
				continue
			case "📊 查单":
				h.cmdStatus(update.Message)
				continue
			case "👤 客服":
				h.reply(update.Message, fmt.Sprintf("联系客服：%s", h.config.SupportURL))
				continue
			}

			// 命令处理
			if update.Message.IsCommand() {
				delete(h.userStates, userID)
				delete(h.premiumDraft, userID)
				h.handleCommand(update.Message)
				continue
			}

			// 状态机：等待充值金额
			if state, ok := h.userStates[userID]; ok && state == "awaiting_deposit_amount" {
				h.handleDepositAmount(update.Message)
				continue
			}

			// 状态机：等待目标用户名
			if state, ok := h.userStates[userID]; ok && strings.HasPrefix(state, "awaiting_username") {
				h.handleUsernameInput(update.Message)
				continue
			}

			// 未知消息
			h.reply(update.Message, "请发送 /start 打开主菜单，或点击下方按钮。")
		}
	}
}

func (h *Handler) Stop() {
	close(h.stopCh)
	h.bot.StopReceivingUpdates()
}

// ==================== 底部键盘 ====================

func (h *Handler) bottomKeyboard() tgbotapi.ReplyKeyboardMarkup {
	return tgbotapi.NewReplyKeyboard(
		tgbotapi.NewKeyboardButtonRow(
			tgbotapi.NewKeyboardButton("🏠 开始菜单"),
			tgbotapi.NewKeyboardButton("👤 个人中心"),
		),
		tgbotapi.NewKeyboardButtonRow(
			tgbotapi.NewKeyboardButton("💰 充值"),
			tgbotapi.NewKeyboardButton("📊 查单"),
		),
		tgbotapi.NewKeyboardButtonRow(
			tgbotapi.NewKeyboardButton("👤 客服"),
		),
	)
}

// ==================== 启动恢复 ====================

func (h *Handler) recoverStuckOrders() {
	orders, err := h.db.GetPremiumOrdersInFulfillment()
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
			log.Printf("[Recover] 重跑 paid 订单 #%s @%s %d月\n", o.OrderNo, o.TargetUsername, o.Duration)
			go h.fulfillOrder(o.OrderNo)
		case "processing":
			processingCount++
			processingList = append(processingList,
				fmt.Sprintf("#%s @%s %d月 (req_id=%s)", o.OrderNo, o.TargetUsername, o.Duration, o.FragmentReqID))
		}
	}

	log.Printf("[Bot] 恢复完成: paid=%d 已重跑, processing=%d 需人工核查\n", paidCount, processingCount)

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

// ==================== 命令 ====================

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

// ==================== 主菜单 ====================

func (h *Handler) showMainMenu(chatID int64, userID int64) {
	delete(h.userStates, userID)
	delete(h.premiumDraft, userID)

	balance, _ := h.db.GetWalletBalance(userID)

	text := fmt.Sprintf(
		"🤖 *Telegram Premium 自动代开*\n\n"+
			"💰 钱包余额：*%.2f USDT*\n\n"+
			"请选择开通时长：",
		balance,
	)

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

	// 同时发送底部键盘
	kbMsg := tgbotapi.NewMessage(chatID, "💡 使用下方按钮快速操作：")
	kbMsg.ReplyMarkup = h.bottomKeyboard()
	h.bot.Send(kbMsg)
}

// ==================== 个人中心 ====================

func (h *Handler) showProfile(msg *tgbotapi.Message) {
	userID := msg.From.ID
	balance, _ := h.db.GetWalletBalance(userID)

	text := fmt.Sprintf(
		"👤 *个人中心*\n\n"+
		"🆔 用户 ID：`%d`\n"+
		"💰 钱包余额：*%.2f USDT*\n\n"+
		"💡 使用下方按钮快速操作。",
		userID, balance,
	)

	reply := tgbotapi.NewMessage(msg.Chat.ID, text)
	reply.ParseMode = "Markdown"
	reply.ReplyMarkup = h.bottomKeyboard()
	h.bot.Send(reply)
}
// ==================== 充值流程 ====================

func (h *Handler) startRechargeFlow(msg *tgbotapi.Message) {
	userID := msg.From.ID
	delete(h.userStates, userID)

	h.userStates[userID] = "awaiting_deposit_amount"

	text := "💰 *钱包充值*\n\n请输入您要充值的金额（USDT）：\n例如发送：`5`\n\n系统将生成带三位小数尾号的唯一金额，请按精确金额转账。"
	reply := tgbotapi.NewMessage(msg.Chat.ID, text)
	reply.ParseMode = "Markdown"
	h.bot.Send(reply)
}

func (h *Handler) handleDepositAmount(msg *tgbotapi.Message) {
	userID := msg.From.ID
	text := strings.TrimSpace(msg.Text)

	var baseAmount float64
	if _, err := fmt.Sscanf(text, "%f", &baseAmount); err != nil || baseAmount <= 0 {
		h.reply(msg, "❌ 请输入有效金额（数字），例如：5")
		return
	}
	if baseAmount > 1000 {
		h.reply(msg, "❌ 单笔充值上限 1000 USDT")
		return
	}

	delete(h.userStates, userID)

	order, err := h.db.CreateDepositOrder(userID, baseAmount)
	if err != nil {
		log.Printf("[Recharge] 创建充值订单失败: %v\n", err)
		h.reply(msg, "⚠️ 创建订单失败，请稍后重试")
		return
	}

	replyText := fmt.Sprintf(
		"📦 *充值订单已创建*\n\n"+
			"🔢 订单号：`#%s`\n"+
			"💰 充值金额：*%.2f USDT*\n\n"+
			"━━━━━━━━━━━━━━\n"+
			"💳 请向以下地址转账：\n\n"+
			"`%s`\n\n"+
			"━━━━━━━━━━━━━━\n"+
			"⚠️ *必须转账 %.3f USDT*\n"+
			"系统通过金额后三位 `%s` 识别订单。\n"+
			"转错金额将无法自动到账！\n\n"+
			"✅ 支付后自动检测，无需联系客服\n"+
			"⏰ 订单有效期：30 分钟",
		order.OrderNo,
		baseAmount,
		h.config.USDTAddress,
		order.PayAmount,
		order.OrderNo,
	)

	reply := tgbotapi.NewMessage(msg.Chat.ID, replyText)
	reply.ParseMode = "Markdown"
	h.bot.Send(reply)

	// 通知管理员：新充值订单
	go h.notifyAdminOrder(fmt.Sprintf("📥 <b>新充值订单（Go）</b>\n用户：<code>%d</code>\n金额：<b>%.2f</b> USDT\n订单号：<code>%s</code>\n转账金额：<b>%.3f</b> USDT", userID, baseAmount, order.OrderNo, order.PayAmount))
}

// ==================== Premium 购买流程 ====================

func (h *Handler) showDetail(callback *tgbotapi.CallbackQuery, duration int) {
	userID := callback.From.ID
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
		"✅ 您正在购买：🎉%d个月飞机会员~链接自助开通\n\n"+
			"💰 价格：*%.2f USDT*\n"+
			"🏢 库存：*%d*\n\n"+
			"❗️ 未使用过本店商品的，请先少量购买测试，以免造成不必要的争执！谢谢合作！",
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
			tgbotapi.NewInlineKeyboardButtonURL("👤 联系客服", h.config.SupportURL),
		),
	)

	edit := tgbotapi.NewEditMessageTextAndMarkup(
		callback.Message.Chat.ID, callback.Message.MessageID, text, keyboard,
	)
	edit.ParseMode = "Markdown"
	h.bot.Send(edit)
	h.answerCallback(callback.ID, "")
}

func (h *Handler) startBuyFlow(userID int64, chatID int64, messageID int, duration int) {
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
		"📝 请输入要开通的 Telegram 用户名\n\n"+
			"⚠️ 注意：\n"+
			"• 不需要输入 @ 符号\n"+
			"• 确保用户名正确（开通后无法退款）\n"+
			"• 对方需*未开通*过 Premium",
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
		delete(h.userStates, userID)
		h.reply(msg, "⚠️ 会话已过期，请发送 /start 重新开始")
		return
	}

	username := strings.TrimSpace(msg.Text)
	username = strings.TrimPrefix(username, "@")

	if username == "" || len(username) < 5 || len(username) > 32 || !isValidUsername(username) {
		h.reply(msg, "❌ 请输入有效的 Telegram 用户名（5-32位字母/数字/下划线，不带 @）")
		return
	}

	// 防重复下单
	recent, err := h.db.GetUserRecentPremiumOrder(userID, 10)
	if err != nil {
		log.Printf("[Input] 查询近期订单失败: user=%d err=%v\n", userID, err)
		h.reply(msg, "⚠️ 系统繁忙，请稍后重试")
		delete(h.userStates, userID)
		return
	}
	if recent != nil {
		log.Printf("[Input] 阻止重复下单: user=%d, existing=#%s\n", userID, recent.OrderNo)
		h.reply(msg, fmt.Sprintf("⚠️ 你已有进行中的订单 #%s\n请等待完成后或联系客服取消", recent.OrderNo))
		delete(h.userStates, userID)
		return
	}

	h.premiumDraft[userID] = PremiumDraft{Duration: duration, Username: username}
	delete(h.userStates, userID)

	var price float64
	switch duration {
	case 3:
		price = h.config.Price3M
	case 6:
		price = h.config.Price6M
	case 12:
		price = h.config.Price12M
	}

	balance, _ := h.db.GetWalletBalance(userID)
	safeUsername := escapeMarkdown(username)

	text := fmt.Sprintf(
		"📋 *订单确认*\n\n"+
			"👤 开通用户：@%s\n"+
			"📅 时长：*%d 个月*\n"+
			"💰 金额：*%.2f USDT*\n"+
			"💳 钱包余额：*%.2f USDT*\n\n"+
			"━━━━━━━━━━━━━━\n"+
			"⚠️ 确认后将直接从钱包余额扣款\n"+
			"余额不足请点击「💰 充值」按钮充值",
		safeUsername, duration, price, balance,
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
		h.reply(msg, "⚠️ 系统异常，请稍后重试")
	} else {
		log.Printf("[Input] ✅ 确认消息已发送: msgID=%d\n", sent.MessageID)
	}
}

// ==================== 确认下单（扣余额 → Fragment） ====================

func (h *Handler) confirmOrder(callback *tgbotapi.CallbackQuery) {
	userID := callback.From.ID
	draft, ok := h.premiumDraft[userID]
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

	balance, _ := h.db.GetWalletBalance(userID)
	safeUsername := escapeMarkdown(draft.Username)

	// 余额不足
	if balance < price {
		shortage := price - balance
		text := fmt.Sprintf(
			"❌ *余额不足*\n\n"+
				"👤 开通用户：@%s\n"+
				"📅 时长：*%d 个月*\n"+
				"💰 需要：*%.2f USDT*\n"+
				"💳 当前余额：*%.2f USDT*\n"+
				"⚠️ 还差：*%.2f USDT*\n\n"+
				"请点击底部「💰 充值」按钮充值后再试。",
			safeUsername, draft.Duration, price, balance, shortage,
		)
		keyboard := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("🏠 返回主菜单", "menu:main"),
			),
		)
		edit := tgbotapi.NewEditMessageTextAndMarkup(
			callback.Message.Chat.ID, callback.Message.MessageID, text, keyboard,
		)
		edit.ParseMode = "Markdown"
		h.bot.Send(edit)
		h.answerCallback(callback.ID, "余额不足")
		return
	}

	// 创建订单
	order, err := h.db.CreatePremiumOrder(userID, callback.From.UserName, draft.Username, draft.Duration, price)
	if err != nil {
		log.Printf("[Bot] 创建 Premium 订单失败: %v\n", err)
		h.answerCallback(callback.ID, "创建订单失败，请稍后重试")
		return
	}

	// 扣余额
	if err := h.db.DeductWalletBalance(userID, price, order.OrderNo); err != nil {
		log.Printf("[Bot] 扣款失败: %v\n", err)
		h.db.MarkPremiumFailed(order.OrderNo)
		text := fmt.Sprintf(
			"❌ *扣款失败*\n\n%v\n\n请确认余额充足后重试。", err,
		)
		keyboard := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("🏠 返回主菜单", "menu:main"),
			),
		)
		edit := tgbotapi.NewEditMessageTextAndMarkup(
			callback.Message.Chat.ID, callback.Message.MessageID, text, keyboard,
		)
		edit.ParseMode = "Markdown"
		h.bot.Send(edit)
		h.answerCallback(callback.ID, "扣款失败")
		return
	}

	// 标记已付款 — 失败时必须退款，否则订单卡 pending 且钱已扣、恢复逻辑不会重试
	if err := h.db.MarkPremiumPaid(order.OrderNo); err != nil {
		log.Printf("[Bot] ❌ 标记 paid 失败，立即退款: #%s err=%v\n", order.OrderNo, err)
		if refundErr := h.db.RefundWalletBalance(userID, price); refundErr != nil {
			log.Printf("[Bot] 🚨 退款也失败！需人工处理: user=%d amount=%.2f order=#%s err=%v\n",
				userID, price, order.OrderNo, refundErr)
			h.notifyAdmin(fmt.Sprintf("🚨 严重：标记 paid + 退款双重失败！user=%d amount=%.2f order=#%s",
				userID, price, order.OrderNo))
		}
		text := fmt.Sprintf(
			"❌ *下单失败*\n\n系统异常，%.2f USDT 已退回钱包。\n请稍后重试或联系客服。", price,
		)
		keyboard := tgbotapi.NewInlineKeyboardMarkup(
			tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("🏠 返回主菜单", "menu:main"),
			),
		)
		edit := tgbotapi.NewEditMessageTextAndMarkup(
			callback.Message.Chat.ID, callback.Message.MessageID, text, keyboard,
		)
		edit.ParseMode = "Markdown"
		h.bot.Send(edit)
		h.answerCallback(callback.ID, "系统异常，已退款")
		return
	}

	delete(h.premiumDraft, userID)
	delete(h.userStates, userID)

	// 通知管理员：新代充订单
	go h.notifyAdminOrder(fmt.Sprintf("🛒 <b>新代充订单（Go）</b>\n订单号：<code>#%s</code>\n用户：<code>%d</code>\n目标：@%s\n时长：<b>%d 个月</b>\n金额：<b>%.2f</b> USDT", order.OrderNo, userID, draft.Username, draft.Duration, price))

	newBalance, _ := h.db.GetWalletBalance(userID)

	text := fmt.Sprintf(
		"✅ *下单成功！*\n\n"+
			"🔢 订单号：`#%s`\n"+
			"👤 开通用户：@%s\n"+
			"📅 时长：*%d 个月*\n"+
			"💰 已扣款：*%.2f USDT*\n"+
			"💳 剩余余额：*%.2f USDT*\n\n"+
			"🔄 正在自动开通中，请稍候...",
		order.OrderNo,
		safeUsername,
		draft.Duration,
		price,
		newBalance,
	)

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("📊 查询订单状态", "menu:status"),
		),
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🏠 返回主菜单", "menu:main"),
		),
	)

	edit := tgbotapi.NewEditMessageTextAndMarkup(
		callback.Message.Chat.ID, callback.Message.MessageID, text, keyboard,
	)
	edit.ParseMode = "Markdown"
	sent, err := h.bot.Send(edit)
	if err != nil {
		log.Printf("[Bot] ❌ 发送确认消息失败: %v\n", err)
		fallback := tgbotapi.NewMessage(callback.Message.Chat.ID, fmt.Sprintf(
			"✅ 下单成功！#%s\n👤 @%s %d月\n💰 已扣款 %.2f USDT\n🔄 正在开通中...",
			order.OrderNo, draft.Username, draft.Duration, price,
		))
		h.bot.Send(fallback)
	} else {
		log.Printf("[Bot] ✅ 确认消息已发送: msgID=%d\n", sent.MessageID)
	}

	h.answerCallback(callback.ID, "下单成功！正在开通...")

	// 异步执行 Fragment 开通
	go h.fulfillOrder(order.OrderNo)
}

// ==================== 使用说明 ====================

func (h *Handler) showUsage(callback *tgbotapi.CallbackQuery) {
	text := "📖 *使用说明*\n\n" +
		"1️⃣ 先点击「💰 充值」向钱包充值 USDT\n" +
		"2️⃣ 选择套餐并点击「购买」\n" +
		"3️⃣ 输入要开通的 Telegram 用户名\n" +
		"4️⃣ 确认后直接从钱包余额扣款开通\n\n" +
		"⚠️ 充值通过 TRC20 链上转账，小数后三位为订单识别码\n" +
		"💡 首次使用请先小额测试\n" +
		"🕐 充值订单有效期 30 分钟"

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🔙 返回", "menu:main"),
		),
	)

	edit := tgbotapi.NewEditMessageTextAndMarkup(
		callback.Message.Chat.ID, callback.Message.MessageID, text, keyboard,
	)
	edit.ParseMode = "Markdown"
	h.bot.Send(edit)
}

// ==================== 查询订单 ====================

func (h *Handler) showStatusInline(callback *tgbotapi.CallbackQuery) {
	order, err := h.db.GetUserLatestPremiumOrder(callback.From.ID)
	if err != nil || order == nil {
		h.answerCallback(callback.ID, "📭 暂无订单记录")
		return
	}

	statusText := map[string]string{
		"pending":    "⏳ 待处理",
		"paid":       "✅ 已付款，处理中",
		"processing": "🔄 正在开通中...",
		"completed":  "🎉 已开通完成",
		"failed":     "❌ 开通失败（已退款）",
	}[order.Status]

	text := fmt.Sprintf(
		"📊 订单状态\n\n"+
			"🔢 订单号：`#%s`\n"+
			"👤 开通：@%s\n"+
			"📅 时长：%d 个月\n"+
			"💰 金额：%.2f USDT\n"+
			"📌 状态：%s",
		order.OrderNo, escapeMarkdown(order.TargetUsername), order.Duration,
		order.AmountUSDT, statusText,
	)

	keyboard := tgbotapi.NewInlineKeyboardMarkup(
		tgbotapi.NewInlineKeyboardRow(
			tgbotapi.NewInlineKeyboardButtonData("🏠 返回主菜单", "menu:main"),
		),
	)

	edit := tgbotapi.NewEditMessageTextAndMarkup(
		callback.Message.Chat.ID, callback.Message.MessageID, text, keyboard,
	)
	edit.ParseMode = "Markdown"
	h.bot.Send(edit)
	h.answerCallback(callback.ID, "")
}

func (h *Handler) cmdStatus(msg *tgbotapi.Message) {
	order, err := h.db.GetUserLatestPremiumOrder(msg.From.ID)
	if err != nil || order == nil {
		h.reply(msg, "📭 暂无订单记录。\n发送 /start 查看菜单")
		return
	}

	statusText := map[string]string{
		"pending":    "⏳ 待处理",
		"paid":       "✅ 已付款，处理中",
		"processing": "🔄 正在开通中...",
		"completed":  "🎉 已开通完成",
		"failed":     "❌ 开通失败（已退款）",
	}[order.Status]

	text := fmt.Sprintf(
		"📊 订单状态\n\n"+
			"🔢 订单号：`#%s`\n"+
			"👤 开通：@%s\n"+
			"📅 时长：%d 个月\n"+
			"💰 金额：%.2f USDT\n"+
			"📌 状态：%s",
		order.OrderNo, escapeMarkdown(order.TargetUsername), order.Duration,
		order.AmountUSDT, statusText,
	)

	msg2 := tgbotapi.NewMessage(msg.Chat.ID, text)
	msg2.ParseMode = "Markdown"
	h.bot.Send(msg2)
}

// ==================== 回调路由 ====================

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
		delete(h.premiumDraft, userID)
		h.showMainMenu(callback.Message.Chat.ID, userID)
		h.answerCallback(callback.ID, "已取消")

	case strings.HasPrefix(data, "menu:detail:"):
		duration := parseMenuInt(data, "menu:detail:")
		if duration > 0 {
			h.showDetail(callback, duration)
		} else {
			h.answerCallback(callback.ID, "参数错误")
		}

	case strings.HasPrefix(data, "menu:buy:"):
		duration := parseMenuInt(data, "menu:buy:")
		if duration > 0 {
			h.startBuyFlow(userID, callback.Message.Chat.ID, callback.Message.MessageID, duration)
			h.answerCallback(callback.ID, "")
		} else {
			h.answerCallback(callback.ID, "参数错误")
		}

	case strings.HasPrefix(data, "menu:confirm:"):
		h.confirmOrder(callback)

	case data == "menu:status":
		h.showStatusInline(callback)

	default:
		h.answerCallback(callback.ID, "未知操作")
	}
}

// ==================== Fragment 开通（保持原逻辑） ====================

func (h *Handler) fulfillOrder(orderNo string) {
	log.Printf("[Fulfill] 开始处理订单 #%s\n", orderNo)

	order, err := h.db.GetPremiumOrderByNo(orderNo)
	if err != nil || order == nil {
		log.Printf("[Fulfill] 获取订单失败: %v\n", err)
		h.db.MarkPremiumFailed(orderNo)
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
		h.db.MarkPremiumFailed(orderNo)
		if h.refundOrAlert(order.TelegramUserID, order.AmountUSDT, orderNo) {
			h.notifyAdmin(fmt.Sprintf("❌ 搜索用户失败(已退款): #%s @%s, err: %v", orderNo, order.TargetUsername, err))
			h.notifyUser(order.TelegramUserID, fmt.Sprintf(
				"❌ 订单 #%s 开通失败：找不到用户 @%s\n💰 %.2f USDT 已退回钱包\n请联系客服处理",
				orderNo, safeUsername, order.AmountUSDT,
			))
		}
		return
	}

	reqID, err := h.fragment.InitGiftRequest(recipient, order.Duration)
	if err != nil {
		if h.handleCookieExpired(err, orderNo, order) {
			return
		}
		log.Printf("[Fulfill] 初始化请求失败: %v\n", err)
		h.db.MarkPremiumFailed(orderNo)
		if h.refundOrAlert(order.TelegramUserID, order.AmountUSDT, orderNo) {
			h.notifyAdmin(fmt.Sprintf("❌ 初始化请求失败(已退款): #%s, err: %v", orderNo, err))
			h.notifyUser(order.TelegramUserID, fmt.Sprintf(
				"❌ 订单 #%s 开通失败：初始化请求异常\n💰 %.2f USDT 已退回钱包\n请联系客服处理",
				orderNo, order.AmountUSDT,
			))
		}
		return
	}
	if err := h.db.MarkPremiumProcessing(orderNo, reqID); err != nil {
		log.Printf("[Fulfill] 标记 processing 失败，立即退款: #%s err=%v\n", orderNo, err)
		h.db.MarkPremiumFailed(orderNo)
		h.refundOrAlert(order.TelegramUserID, order.AmountUSDT, orderNo)
		h.notifyUser(order.TelegramUserID, fmt.Sprintf(
			"订单 #%s 开通失败：系统异常\n%.2f USDT 已退回钱包\n请联系客服处理",
			orderNo, order.AmountUSDT,
		))
		return
	}

	expireTime, err := h.fragment.ConfirmOrder(reqID)
	if err != nil {
		if h.handleCookieExpired(err, orderNo, order) {
			return
		}
		log.Printf("[Fulfill] 确认订单失败: %v\n", err)
		h.db.MarkPremiumFailed(orderNo)
		if h.refundOrAlert(order.TelegramUserID, order.AmountUSDT, orderNo) {
			h.notifyAdmin(fmt.Sprintf("❌ 确认订单失败(已退款): #%s, err: %v", orderNo, err))
			h.notifyUser(order.TelegramUserID, fmt.Sprintf(
				"❌ 订单 #%s 开通失败：确认订单异常\n💰 %.2f USDT 已退回钱包\n请联系客服处理",
				orderNo, order.AmountUSDT,
			))
		}
		return
	}
	log.Printf("[Fulfill] 订单 #%s 过期时间: %s\n", orderNo, expireTime.Format("2006-01-02 15:04:05"))

	ref, amount, err := h.fragment.GetPaymentInfo(reqID)
	if err != nil {
		if h.handleCookieExpired(err, orderNo, order) {
			return
		}
		log.Printf("[Fulfill] 获取支付信息失败: %v\n", err)
		h.db.MarkPremiumFailed(orderNo)
		if h.refundOrAlert(order.TelegramUserID, order.AmountUSDT, orderNo) {
			h.notifyAdmin(fmt.Sprintf("❌ 获取支付信息失败(已退款): #%s, err: %v", orderNo, err))
			h.notifyUser(order.TelegramUserID, fmt.Sprintf(
				"❌ 订单 #%s 开通失败：获取支付信息异常\n💰 %.2f USDT 已退回钱包\n请联系客服处理",
				orderNo, order.AmountUSDT,
			))
		}
		return
	}

	log.Printf("[Fulfill] 执行 TON 支付: %s TON, ref: %s\n", amount, ref)
	txHash, err := fragment.ExecutePayment(h.config.Mnemonic,
		fmt.Sprintf("%d", order.Duration), amount, ref)
	if err != nil {
		log.Printf("[Fulfill] TON 支付失败: %v\n", err)
		h.db.MarkPremiumFailed(orderNo)
		if h.refundOrAlert(order.TelegramUserID, order.AmountUSDT, orderNo) {
			h.notifyAdmin(fmt.Sprintf("❌ TON支付失败(已退款): #%s @%s %d月, err: %v", orderNo, order.TargetUsername, order.Duration, err))
			h.notifyUser(order.TelegramUserID, fmt.Sprintf(
				"❌ 订单 #%s TON支付失败\n💰 %.2f USDT 已退回钱包\n请联系客服处理",
				orderNo, order.AmountUSDT,
			))
		}
		return
	}

	h.db.MarkPremiumCompleted(orderNo, ref)
	log.Printf("[Fulfill] ✅ 订单 #%s 完成! TON tx: %s\n", orderNo, txHash)

	// 通知管理员：代充完成
	go h.notifyAdminOrder(fmt.Sprintf("✅ <b>代充完成（Go）</b>\n订单号：<code>#%s</code>\n目标：@%s\n时长：<b>%d 个月</b>\nTON交易：<code>%s</code>", orderNo, order.TargetUsername, order.Duration, txHash))

	h.notifyUser(order.TelegramUserID, fmt.Sprintf(
		"🎉 开通成功！\n\n"+
			"🔢 订单号：`#%s`\n"+
			"👤 @%s\n"+
			"📅 %d 个月 Premium\n"+
			"💎 TON 交易：`%s`\n\n"+
			"✅ Premium 已送达，感谢购买！",
		orderNo, safeUsername, order.Duration, txHash,
	))
}

func (h *Handler) handleCookieExpired(err error, orderNo string, order *database.PremiumOrder) bool {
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

// ==================== 充值轮询 ====================

func (h *Handler) pollDeposits() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	var lastTimestamp int64

	for {
		select {
		case <-h.stopCh:
			return
		case <-ticker.C:
			func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("[Deposit] ⚠️ checkDeposits panic 恢复: %v\n", r)
					}
				}()
				h.checkDeposits(&lastTimestamp)
			}()
		}
	}
}

func (h *Handler) checkDeposits(lastTimestamp *int64) {
	orders, err := h.db.GetPendingDeposits()
	if err != nil {
		log.Printf("[Deposit] 获取待充值订单失败: %v\n", err)
		return
	}
	if len(orders) == 0 {
		return
	}

	amountMap := make(map[string]*database.DepositOrder) // orderNo → order
	for _, o := range orders {
		amountMap[o.OrderNo] = o
	}

	since := *lastTimestamp
	if since == 0 {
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
		log.Printf("[Deposit] 查询转账失败: %v\n", err)
		return
	}

	if len(transfers) > 0 {
		last := transfers[len(transfers)-1].BlockTimestamp
		if last > *lastTimestamp {
			*lastTimestamp = last
		}
	}

	// 匹配：金额 → 订单
	txSet := make(map[string]bool)
	for _, tx := range transfers {
		if txSet[tx.TxHash] {
			continue
		}
		txSet[tx.TxHash] = true

		if !strings.EqualFold(tx.To, h.config.USDTAddress) {
			continue
		}

		orderNo := payment.ExtractOrderNo(tx.Amount)
		if orderNo == "" {
			continue
		}

		// 精确匹配 pending 订单（O(1) map 查找）
		matchedOrder := amountMap[orderNo]
		if matchedOrder == nil || abs(tx.Amount-matchedOrder.PayAmount) >= 0.0001 {
			continue
		}

		// 检查过期
		if time.Since(matchedOrder.CreatedAt) > 30*time.Minute {
			h.db.MarkDepositExpired(matchedOrder.ID)
			log.Printf("[Deposit] 充值订单 #%s 已过期\n", matchedOrder.OrderNo)
			continue
		}

		// 事务化确认+入账：CAS 抢占订单 + 加余额一步完成
		// 避免"已 confirmed 但未加余额"的中间态导致用户丢钱
		won, newBalance, err := h.db.ConfirmAndCreditDeposit(
			matchedOrder.ID, matchedOrder.UserID, matchedOrder.Amount, tx.TxHash,
		)
		if err != nil {
			log.Printf("[Deposit] 确认+入账失败: %v\n", err)
			h.notifyAdmin(fmt.Sprintf("⚠️ 入账失败: user=%d amount=%.2f tx=%s err=%v",
				matchedOrder.UserID, matchedOrder.Amount, tx.TxHash, err))
			continue
		}
		if !won {
			// 已被另一个 bot（Python 或其他 Go 实例）确认
			continue
		}

		log.Printf("[Deposit] ✅ 充值到账: user=%d amount=%.2f tx=%s new_balance=%.2f\n",
			matchedOrder.UserID, matchedOrder.Amount, tx.TxHash[:16], newBalance)

		h.notifyUser(matchedOrder.UserID, fmt.Sprintf(
			"💰 *充值到账！*\n\n"+
				"🔢 订单号：`#%s`\n"+
				"💵 金额：*%.2f USDT*\n"+
				"💳 余额：*%.2f USDT*",
			matchedOrder.OrderNo, matchedOrder.Amount, newBalance,
		))

		// 通知管理员：充值到账
		go h.notifyAdminOrder(fmt.Sprintf("💰 <b>充值到账（Go）</b>\n用户：<code>%d</code>\n金额：<b>%.2f</b> USDT\n交易：<code>%s...</code>", matchedOrder.UserID, matchedOrder.Amount, tx.TxHash[:16]))

		// 从 orders 列表移除已处理的订单，避免后续重复
		for i, o := range orders {
			if o.ID == matchedOrder.ID {
				orders = append(orders[:i], orders[i+1:]...)
				break
			}
		}
	}

	// 过期检查
	now := time.Now()
	for _, o := range orders {
		if now.Sub(o.CreatedAt) > 30*time.Minute {
			h.db.MarkDepositExpired(o.ID)
			log.Printf("[Deposit] 充值订单 #%s 已过期\n", o.OrderNo)
		}
	}
}

// ==================== 工具方法 ====================

func (h *Handler) reply(msg *tgbotapi.Message, text string) {
	m := tgbotapi.NewMessage(msg.Chat.ID, text)
	h.bot.Send(m)
}

func (h *Handler) answerCallback(id string, text string) {
	callback := tgbotapi.NewCallback(id, text)
	h.bot.Request(callback)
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
	msg := tgbotapi.NewMessage(h.config.AdminID, text)
	if _, err := h.bot.Send(msg); err != nil {
		log.Printf("[Bot] 通知管理员失败: %v\n", err)
	}
}

// refundOrAlert 退款并检查错误，退款失败时紧急通知管理员。
// 返回 true 表示退款成功。
func (h *Handler) refundOrAlert(userID int64, amount float64, orderNo string) bool {
	if err := h.db.RefundWalletBalance(userID, amount); err != nil {
		log.Printf("[Fulfill] 🚨 退款失败！需人工处理: user=%d amount=%.2f order=#%s err=%v\n",
			userID, amount, orderNo, err)
		h.notifyAdmin(fmt.Sprintf("🚨 严重：退款失败！user=%d amount=%.2f order=#%s err=%v",
			userID, amount, orderNo, err))
		return false
	}
	return true
}

// notifyAdminOrder 通过独立 Bot Token 发送订单通知给管理员
func (h *Handler) notifyAdminOrder(text string) {
	if h.config.AdminNotifyBotToken == "" || h.config.AdminNotifyChatID == 0 {
		return
	}
	url := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", h.config.AdminNotifyBotToken)
	body := map[string]interface{}{
		"chat_id":    h.config.AdminNotifyChatID,
		"text":       text,
		"parse_mode": "HTML",
	}
	jsonBody, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", bytes.NewReader(jsonBody))
	if err != nil {
		log.Printf("[Bot] 管理员通知发送失败: %v\n", err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		log.Printf("[Bot] 管理员通知 HTTP %d\n", resp.StatusCode)
	}
}

func escapeMarkdown(s string) string {
	replacer := strings.NewReplacer(
		"_", "\\_",
		"*", "\\*",
		"`", "\\`",
		"[", "\\[",
	)
	return replacer.Replace(s)
}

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

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}
