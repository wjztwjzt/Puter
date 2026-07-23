package bot

import (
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
	Token        string
	USDTAddress  string
	FragmentHash string
	FragmentCookie string
	Mnemonic     string
	Price3M      float64
	Price6M      float64
	Price12M     float64
}

// Handler 机器人处理器
type Handler struct {
	bot      *tgbotapi.BotAPI
	db       *database.DB
	fragment *fragment.Client
	verifier *payment.Verifier
	config   Config
	stopCh   chan struct{}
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
		bot:      bot,
		db:       db,
		fragment: fragment.NewClient(config.FragmentHash, config.FragmentCookie),
		verifier: payment.NewVerifier(config.USDTAddress),
		config:   config,
		stopCh:   make(chan struct{}),
	}, nil
}

// Start 启动机器人（阻塞）
func (h *Handler) Start() {
	// 启动支付轮询
	go h.pollPayments()

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60
	updates := h.bot.GetUpdatesChan(u)

	log.Println("[Bot] 机器人已启动，等待消息...")

	for update := range updates {
		if update.Message == nil {
			continue
		}
		if update.Message.IsCommand() {
			h.handleCommand(update.Message)
		}
	}
}

// Stop 停止机器人
func (h *Handler) Stop() {
	close(h.stopCh)
	h.bot.StopReceivingUpdates()
}

func (h *Handler) handleCommand(msg *tgbotapi.Message) {
	switch msg.Command() {
	case "start":
		h.cmdStart(msg)
	case "buy":
		h.cmdBuy(msg)
	case "status":
		h.cmdStatus(msg)
	case "price":
		h.cmdPrice(msg)
	default:
		h.reply(msg, "未知命令。可用命令: /start /buy /price /status")
	}
}

func (h *Handler) cmdStart(msg *tgbotapi.Message) {
	text := fmt.Sprintf(
		`🤖 Telegram Premium 自动代开机器人

📋 使用说明：
/buy @用户名 月份 — 下单购买

📅 月份可选：3 / 6 / 12
💳 付款方式：USDT (TRC20)

🔰 流程：
1. 发送 /buy @username 3
2. 向指定地址转账 USDT（带末尾订单号）
3. 系统自动检测到账 → 自动开通
4. 开通后通知你

💰 /price — 查看价格`,
	)
	h.reply(msg, text)
}

func (h *Handler) cmdPrice(msg *tgbotapi.Message) {
	text := fmt.Sprintf(
		`💰 价格表 (USDT-TRC20)

├ 3 个月 Premium：%.0f USDT
├ 6 个月 Premium：%.0f USDT
└ 12 个月 Premium：%.0f USDT

💡 下单示例：/buy @username 3`,
		h.config.Price3M,
		h.config.Price6M,
		h.config.Price12M,
	)
	h.reply(msg, text)
}

func (h *Handler) cmdBuy(msg *tgbotapi.Message) {
	args := strings.Fields(msg.CommandArguments())
	if len(args) < 2 {
		h.reply(msg, "❌ 格式错误\n正确格式：/buy @用户名 月份\n例如：/buy @durov 3")
		return
	}

	targetUsername := strings.TrimPrefix(args[0], "@")
	months := 0
	fmt.Sscanf(args[1], "%d", &months)

	if months != 3 && months != 6 && months != 12 {
		h.reply(msg, "❌ 月份只支持 3、6、12\n例如：/buy @username 3")
		return
	}

	if targetUsername == "" {
		h.reply(msg, "❌ 请输入有效的 Telegram 用户名")
		return
	}

	// 防重复下单（30分钟内）
	recent, _ := h.db.GetUserRecentOrder(msg.From.ID, 30)
	if recent != nil {
		h.reply(msg, fmt.Sprintf("⚠️ 你已有进行中的订单 #%s，请先完成或等待过期", recent.OrderNo))
		return
	}

	// 获取价格
	var price float64
	switch months {
	case 3:
		price = h.config.Price3M
	case 6:
		price = h.config.Price6M
	case 12:
		price = h.config.Price12M
	}

	// 创建订单
	order, err := h.db.CreateOrder(msg.From.ID, msg.From.UserName, targetUsername, months, price)
	if err != nil {
		log.Printf("[Bot] 创建订单失败: %v\n", err)
		h.reply(msg, "❌ 创建订单失败，请稍后重试")
		return
	}

	payAmount := payment.GeneratePayAmount(price, order.OrderNo)

	text := fmt.Sprintf(
		`📦 订单已创建

🔢 订单号：<code>#%s</code>
👤 开通用户：@%s
📅 时长：%d 个月
💰 金额：<b>%.3f USDT</b>

━━━━━━━━━━━━━━
💳 请向以下地址转账：

<code>%s</code>
━━━━━━━━━━━━━━

⚠️ <b>重要：必须转账%.3f USDT</b>
系统通过金额后三位 <code>%s</code> 识别订单。
转错金额将无法自动到账！

✅ 支付后自动检测，无需联系客服

⏰ 订单有效期：30 分钟
📊 /status — 查询订单状态`,
		order.OrderNo,
		targetUsername,
		months,
		payAmount,
		h.config.USDTAddress,
		payAmount,
		order.OrderNo,
	)
	msgConfig := tgbotapi.NewMessage(msg.Chat.ID, text)
	msgConfig.ParseMode = "HTML"
	h.bot.Send(msgConfig)
}

func (h *Handler) cmdStatus(msg *tgbotapi.Message) {
	order, err := h.db.GetUserRecentOrder(msg.From.ID, 60)
	if err != nil || order == nil {
		h.reply(msg, "📭 暂无进行中的订单")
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

🔢 订单号：#%s
👤 开通：@%s
📅 时长：%d 个月
💰 金额：%.3f USDT
📌 状态：%s`,
		order.OrderNo, order.TargetUsername, order.Duration,
		order.PayAmount, statusText,
	)
	h.reply(msg, text)
}

func (h *Handler) reply(msg *tgbotapi.Message, text string) {
	m := tgbotapi.NewMessage(msg.Chat.ID, text)
	h.bot.Send(m)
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
			h.checkPayments(&lastTimestamp)
		}
	}
}

func (h *Handler) checkPayments(lastTimestamp *int64) {
	// 获取待付款订单
	orders, err := h.db.GetPendingOrders()
	if err != nil {
		log.Printf("[Payment] 获取待付款订单失败: %v\n", err)
		return
	}
	if len(orders) == 0 {
		return
	}

	// 构建 payAmount → orderNo 映射
	amountMap := make(map[float64]string)
	for _, o := range orders {
		amountMap[o.PayAmount] = o.OrderNo
	}

	// 查询 TRON 转账
	since := *lastTimestamp
	if since == 0 {
		since = time.Now().Add(-5 * time.Minute).UnixMilli()
	}

	transfers, err := h.verifier.PollTransfers(since)
	if err != nil {
		log.Printf("[Payment] 查询转账失败: %v\n", err)
		return
	}

	// 更新最后检查时间
	if len(transfers) > 0 {
		last := transfers[len(transfers)-1].BlockTimestamp
		if last > *lastTimestamp {
			*lastTimestamp = last + 1
		}
	}

	// 匹配订单
	matched := payment.MatchOrder(transfers, amountMap)
	for _, m := range matched {
		h.processPayment(m)
	}
}

func (h *Handler) processPayment(vp payment.VerifiedPayment) {
	// 防重复处理
	processed, err := h.db.IsTxHashProcessed(vp.TxHash)
	if err != nil || processed {
		return
	}

	log.Printf("[Bot] 🎯 检测到付款: 订单 #%s, %.3f USDT, tx: %s\n",
		vp.OrderNo, vp.PayAmount, vp.TxHash[:16])

	// 1. 标记已付款
	if err := h.db.MarkPaid(vp.OrderNo, vp.TxHash); err != nil {
		log.Printf("[Bot] 标记已付款失败: %v\n", err)
		return
	}

	// 2. 记录支付
	h.db.RecordPayment(vp.OrderNo, vp.TxHash, vp.FromAddress, vp.PayAmount,
		time.Now().UnixMilli())

	// 3. 在后台 goroutine 中执行 Fragment 开通流程
	go h.fulfillOrder(vp.OrderNo)
}

func (h *Handler) fulfillOrder(orderNo string) {
	log.Printf("[Fulfill] 开始处理订单 #%s\n", orderNo)

	// 获取订单详情 - 这里需要新增查询方法
	order, err := h.db.GetOrderByNo(orderNo)
	if err != nil || order == nil {
		log.Printf("[Fulfill] 获取订单失败: %v\n", err)
		h.db.MarkFailed(orderNo)
		return
	}

	// 通知用户开始处理
	h.notifyUser(order.TelegramUserID, fmt.Sprintf(
		"✅ 订单 #%s 已收到付款，正在为你开通 @%s %d个月 Premium...",
		orderNo, order.TargetUsername, order.Duration,
	))

	// Step 1: 搜索接收者
	recipient, err := h.fragment.SearchRecipient(order.TargetUsername)
	if err != nil {
		log.Printf("[Fulfill] 搜索用户失败: %v\n", err)
		h.db.MarkFailed(orderNo)
		h.notifyUser(order.TelegramUserID, fmt.Sprintf(
			"❌ 订单 #%s 开通失败：找不到用户 @%s\n请联系客服处理",
			orderNo, order.TargetUsername,
		))
		return
	}

	// Step 2: 初始化礼品请求
	reqID, err := h.fragment.InitGiftRequest(recipient, order.Duration)
	if err != nil {
		log.Printf("[Fulfill] 初始化请求失败: %v\n", err)
		h.db.MarkFailed(orderNo)
		h.notifyUser(order.TelegramUserID, fmt.Sprintf(
			"❌ 订单 #%s 开通失败：初始化请求异常\n请联系客服处理",
			orderNo,
		))
		return
	}
	h.db.MarkProcessing(orderNo, reqID)

	// Step 3: 确认订单
	expireTime, err := h.fragment.ConfirmOrder(reqID)
	if err != nil {
		log.Printf("[Fulfill] 确认订单失败: %v\n", err)
		h.db.MarkFailed(orderNo)
		h.notifyUser(order.TelegramUserID, fmt.Sprintf(
			"❌ 订单 #%s 开通失败：确认订单异常\n请联系客服处理",
			orderNo,
		))
		return
	}
	log.Printf("[Fulfill] 订单 #%s 过期时间: %s\n", orderNo, expireTime.Format("2006-01-02 15:04:05"))

	// Step 4: 获取支付信息
	ref, amount, err := h.fragment.GetPaymentInfo(reqID)
	if err != nil {
		log.Printf("[Fulfill] 获取支付信息失败: %v\n", err)
		h.db.MarkFailed(orderNo)
		h.notifyUser(order.TelegramUserID, fmt.Sprintf(
			"❌ 订单 #%s 开通失败：获取支付信息异常\n请联系客服处理",
			orderNo,
		))
		return
	}

	// Step 5: 执行 TON 支付
	log.Printf("[Fulfill] 执行 TON 支付: %s TON, ref: %s\n", amount, ref)
	txHash, err := fragment.ExecutePayment(h.config.Mnemonic,
		fmt.Sprintf("%d", order.Duration), amount, ref)
	if err != nil {
		log.Printf("[Fulfill] TON 支付失败: %v\n", err)
		h.db.MarkFailed(orderNo)
		h.notifyUser(order.TelegramUserID, fmt.Sprintf(
			"❌ 订单 #%s TON支付失败，请联系客服处理\n错误：%v",
			orderNo, err,
		))
		return
	}

	// Step 6: 标记完成
	h.db.MarkCompleted(orderNo, ref)
	log.Printf("[Fulfill] ✅ 订单 #%s 完成! TON tx: %s\n", orderNo, txHash)

	h.notifyUser(order.TelegramUserID, fmt.Sprintf(
		`🎉 开通成功！

🔢 订单号：#%s
👤 @%s
📅 %d 个月 Premium
💎 TON 交易：<code>%s</code>

✅ Premium 已送达，感谢购买！`,
		orderNo, order.TargetUsername, order.Duration, txHash,
	))
}

func (h *Handler) notifyUser(telegramUserID int64, text string) {
	msg := tgbotapi.NewMessage(telegramUserID, text)
	msg.ParseMode = "HTML"
	if _, err := h.bot.Send(msg); err != nil {
		log.Printf("[Bot] 通知用户 %d 失败: %v\n", telegramUserID, err)
	}
}
