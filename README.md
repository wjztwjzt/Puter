## 关于本项目

 Telegram自动开会员源代码 基于 `Golang` ，这是一个完整的24小时全自动开通TG会员的代码，如果你会一点技术，可无缝对接至你的机器人实现24小时自动代开。

## 开始
~~这只是一个demo版本，没有写配置文件，使用之前，你应该详细阅读源代码里的备注，修改应该代码里备注需要修改的地方。~~  
请仔细查看`.env`配置文件的说明,如配置错误导致付款以后会员未开通，自行负责。

### `.env` 配置项获取说明

| 配置项 | 说明 | 必填 |
|--------|------|------|
| `ResHash` | fragment.com 接口 Hash 值 | ✅ |
| `ResCookie` | fragment.com 登录 Cookie | ✅ |
| `OpenDuration` | 开通月份：`3` / `6` / `12` | ✅ |
| `OpenUserName` | 接收会员的 Telegram 用户名（不带 @） | ✅ |
| `WalletMnemonic` | 付款钱包的助记词（24个单词，空格分隔） | ✅ |

---

#### 1. 获取 `ResHash` 和 `ResCookie`（重要）

这两个值来自 fragment.com，需要你先在浏览器登录：

**步骤：**

1. 打开 https://fragment.com ，点击右上角 **Sign in**，用你的 TON 钱包扫码登录
2. 登录后，按 `F12` 打开开发者工具，切换到 **Network（网络）** 标签
3. 在 fragment.com 随便搜一个用户名（比如输入 `durov`），然后点击 **Gift Premium**
4. 在 Network 中找到任意一个 `api/v1/...` 的请求（类型为 `xhr` 或 `fetch`）
5. 点击该请求，在 **Request Headers** 中找到 `Cookie`，完整复制其值 → 这就是 `ResCookie`
6. 查看该请求的 URL，格式为 `https://fragment.com/api/v1/xxxxxxxx`，最后那串 `xxxxxxxx` → 这就是 `ResHash`

```
# 示例
ResHash="a1b2c3d4e5f6..."
ResCookie="stel_token=xxx; stel_ssid=xxx; stel_dt=xxx"
```

> ⚠️ Cookie 有时效性，过期后需要重新获取。如果程序报 "接口返回异常状态码 401/403"，说明 Cookie 已失效。

#### 2. 配置 `OpenDuration` 和 `OpenUserName`

```
OpenDuration=3        # 只能是 3、6 或 12（单位：月）
OpenUserName="durov"  # 不要带 @ 符号
```

#### 3. 配置 `WalletMnemonic`

这是你付款用的 TON 钱包助记词。**确保钱包内有足够余额**：

```
WalletMnemonic="word1 word2 word3 ... word24"
```

| 时长 | 约需 TON |
|------|----------|
| 3 个月 | ~2 TON |
| 6 个月 | ~4 TON |
| 12 个月 | ~7 TON |

> 💡 建议多预留 **0.05 TON** 作为链上手续费。
>
> ⚠️ **安全提醒**：助记词是钱包的唯一凭证，请勿泄露给任何人。建议使用专门的付款钱包，不要放入大额资金。

### 安装环境
项目运行基于`Golang`，你需要先安装`Golang`

+ Windows
  > https://go.dev/ 前往Golang官方网站进行下载安装，如不会建议Google。
+ Linux
   - Centos  
  > yum install golang
  - Ubuntu  
  > sudo apt-get install golang

### 安装依赖

+ golang  
    >   go mod init   
        go mod tidy   
        或者  
        go install

### 运行OR编译
+ Windows
  > 直接运行  
    go run main.go  
    编译运行  
    go build .
+ Linux
  > 同上，如需在windows下交叉编译Linux 请自行 `golang 交叉编译`


## 实现逻辑

1. 通过解析https://fragment.com的数据
2. 指定开通会员的用户名
3. 解析出相关Payload
4. 携带Payload进行Ton支付
5. 支付完成，开通完成。

## 技术交流/意见反馈

+ MCG技术交流群 https://t.me/MCG_Club

## AD -- 免费领取国际信用卡
>免费领取VISA卡，万事达卡，充值USDT即可随便刷  
可绑微信、支付宝、美区AppStore消费  
24小时自助开卡充值 无需KYC  
无需人工协助，用户可自行免费注册，后台自助实现入金、开卡、绑卡、销卡、查询等操作，支持无限开卡、在线接码。  
✅支持 OpenAi 人工智能 chatGPT PLUS 开通   
✅支持 开通Telegram飞机会员  
➡️➡️➡️ [点击领取你的国际信用卡](https://t.me/pikabaobot?start=0480f979-3)

## AD -- 机器人推广

查币机器人 - 链上信息查询：[查币机](https://t.me/QueryTokenBot)
> 可查地址信息 代币实时价格等等

兑币机 - TRX自动兑换：[兑币机](https://t.me/ConvertTrxBot)
> 自用兑币机，并不是开源版机器人！！！

波场能量机器人：[波场能量机器人](https://t.me/BuyEnergysBot)
> 波场能量租用，有能量时转账USDT不扣TRX，为你节省50-70%的TRX

TG会员秒开机器人：[TG会员秒开-全自动发货](https://t.me/BuySvipBot)
> 24小时自动开通Telegram Premium会员，只需一个用户名即可开通。

## 许可证

根据 MIT 许可证分发。打开 [LICENSE.txt](LICENSE.txt) 查看更多内容。


<p align="right">(<a href="#top">返回顶部</a>)</p>
