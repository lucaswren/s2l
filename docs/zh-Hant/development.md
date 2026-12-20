# 架構、設定與開發

[首頁](../../README.zh-Hant.md) · [English](../en/development.md) · [繁體中文](../zh-Hant/development.md) · [简体中文](../zh-Hans/development.md)

[用戶端接入、DNS 與驗收](clients.md)

## 架構與流量路徑

- **撥號接入**。一般 L2TP 透過 UDP 1701 接入 xl2tpd。啟用 IPsec 時，strongSwan 在 UDP 500/4500 處理 IKEv1 和 NAT-T，再把受保護的 L2TP 交給 xl2tpd。
- **映射與出口**。PPP 驗證映射帳號並分配對端 IPv4。Linux 執行工作階段准入和策略路由，流量經映射的 sing-box TUN 進入所選 SOCKS5 節點或綁定的本機 WAN 介面，DNS 走同一出口。
- **網頁管理**。Vue 透過 Nginx HTTPS 呼叫 Go API。映射設定與狀態持久保存，通訊端等執行階段檔案獨立存放。VPN 撥號位址獨立於管理網址。
- **診斷與驗收**。撥號時間線讀取 journal 中已識別的事件，節點測速衡量伺服器到目標的路徑，映射實測模擬 PPP 轉送。完整路徑使用實際用戶端驗證。見[診斷與驗收](operations.md#診斷與驗收)。

`cmd/s2l/` 負責啟動與關閉；`internal/api/` 提供網頁與指令碼工作階段驗證及管理 API；`internal/service/` 編排映射生命週期。`internal/singbox/`、`network/`、`l2tp/` 負責程序、路由、防火牆與 PPP；`store/`、`model/`、`config/` 處理狀態、模型與設定。`web/src/` 是前端原始碼，`web/dist/` 是需提交的內嵌資源；`script/` 與 `deploy/systemd/` 管理安裝及服務。

`internal/dnsproxy/` 負責每條映射的 DoH/TCP；`internal/diagnostics/` 與 `speedtest/` 負責分階段檢測；`evidence/`、`history/`、`operations/`、`debuglog/` 分別保存持久故障取證、有界歷史、事件通知與暫存日誌。`web/src/i18n/` 集中管理三語言文案，頁面共用 `components/` 與 `utils/`。

原始碼發佈須保留 `web/dist/`、依賴鎖定檔、第三方授權聲明與各平台 Go 實作。`bin/`、`tmp/`、`.test-tmp/`、`web/node_modules/` 及 Python 快取屬於本機產物，清理前先結束相關測試程序，保留仍需分析的診斷資料。瀏覽器測試共用 `script/ui_test_helpers.mjs`，每次結束後停止自己的子程序並刪除暫存設定與後端資料，截圖則保留在 `tmp/`。

## 設定

`vpn_address` 為選填欄位，指定用戶端指南顯示的撥號位址。管理 HTTPS 使用自己的網址及連接埠。

未指定 `-config` 時使用預設設定；明確指定的檔案必須存在且內容為 JSON 物件。檔案不存在或內容為 `null` 時會停止啟動，不會悄悄改用預設值。

以 `config.example.json` 為起點，在合適測試主機使用 `./bin/s2l -config /path/to/config.json`。`listen` 預設 `127.0.0.1:8080`；`admin_user` 與 `admin_pass` 須一起設定，密碼至少 12 字元。範例帳密空白，只允許本機監聽，但反向代理仍可能將未驗證的服務公開，代理前必須設定帳密。

`singbox_bin` 程序預設為 `sing-box`，範例為 `/usr/local/bin/sing-box`；`data_dir` 預設 `./data`，相對於工作目錄，含 `state.json`。安裝服務工作目錄為 `/opt/s2l`。`chap_secrets`、`xl2tpd_conf`、`ppp_options` 分別預設 `/etc/ppp/chap-secrets`、`/etc/xl2tpd/xl2tpd.conf`、`/etc/ppp/options.xl2tpd`。`auto_restore` 預設 `true`，恢復已保存為 `running` 的映射。腳本管理的 `public_url` 等中繼資料不屬於 Go `Config` 欄位。

映射 DNS 僅處理隧道流量。S2L 在啟動前解析 `singbox_bin`，隨後停用映射子行程透過 `PATH` 尋找外部指令，避免註冊系統全域 DNS 路由。建議直接使用 sing-box 執行檔。自訂包裝指令碼需以絕對路徑呼叫輔助指令。

## 從已審閱原始碼安裝

文件優先介紹一鍵安裝。若需安裝指定的已審閱版本，請將 `YOUR_REVIEWED_COMMIT` 替換為該提交 ID，並在新主機執行下列命令；執行最後一步前，審閱安裝腳本與相關管理腳本。

```bash
git clone https://github.com/lucaswren/s2l.git
cd s2l
git checkout YOUR_REVIEWED_COMMIT
sudo env HTTPS_PORT=8443 bash script/install.sh --lang zh-Hant
```

## 建置與貢獻

```bash
npm --prefix web ci
npm --prefix web run build
go build -o bin/s2l ./cmd/s2l
go test ./...
python3 -m unittest discover -s script/tests
```

`make build` 包含前端建置。`make build-go` 和 `make run` 重用既有前端產物。`make test` 執行 Go 測試。`npm --prefix web run dev` 的 API 代理至本機 8080。非 Linux 測試不驗證實際 Linux 隧道，整合驗證須使用授權、可丟棄的 Linux VM。`make run` 啟動本機後端，可能修改主機網路與 PPP 檔案。`make install-service` 統一呼叫 `script/install.sh`，包括依賴、HTTPS 與服務設定，僅在預定全新安裝的主機執行；透過目前的安裝程式部署後可使用 `script/update.sh`。

變更須說明觸發條件、結果與相關驗證；勿提交執行設定、狀態、依賴或秘密。前端變更須重建並提交 `web/dist/`。文件先更新英文，再繁體、簡體中文，保持命令、預設值與法律語意一致。法律來源使用官方連結並記錄查核日期；僅提交有權按 Apache-2.0 授權的內容，保留第三方聲明。依賴更新後執行 `python3 script/collect_frontend_licenses.py` 並提交聲明清單。

文件、介面與服務描述的展示名稱統一為 **S2L**；執行檔、模組與儲存庫路徑、命令、設定鍵及既有程式識別標記保留小寫 `s2l`。協定名稱統一為 SOCKS5、L2TP、IPsec；須區分伺服器端測速與用戶端完整路徑，以及嘗試還原與已驗證的恢復結果。

中文文件依文字系統使用 `zh-Hant`（繁體中文）與 `zh-Hans`（简体中文），遵循 [BCP 47 文字子標籤](https://www.rfc-editor.org/rfc/rfc5646.html#section-2.2.3)。語言標籤表示文字系統，法律適用地區另於內容中說明。檔名、導覽連結與 HTML 語言屬性須保持一致；提交前執行 `python3 script/check_docs.py` 檢查本地文件連結。


## 診斷整合測試

```bash
# 先建置 web/dist；需要 Chrome、Node.js 22+ 和 Python 3。
node script/test_ui.mjs
node script/test_auth_ui.mjs

# 僅限隔離 Linux 測試主機，需核心 PPP/L2TP 支援及測試相依套件。
go test -c -o /tmp/s2l-l2tp.test ./internal/service
sudo python3 script/test_l2tp_integration.py --test-binary /tmp/s2l-l2tp.test --singbox /absolute/path/to/sing-box
for transport in ipsec ipsec-nat ipsec-shared-nat ipsec-shared-nat-1701; do
  sudo python3 script/test_l2tp_integration.py --test-binary /tmp/s2l-l2tp.test --singbox /absolute/path/to/sing-box --transport "$transport"
done
```

另行執行本機 WAN 案例，使用同樣五種傳輸條件檢查 WAN 隔離和 DNS，涵蓋普通 L2TP、直連 IPsec、獨立 NAT，以及來源埠不同或相同的共用 NAT。

```bash
for transport in plain ipsec ipsec-nat ipsec-shared-nat ipsec-shared-nat-1701; do
  sudo python3 script/test_l2tp_integration.py --test-binary /tmp/s2l-l2tp.test --singbox /absolute/path/to/sing-box --egress wan --transport "$transport"
done
```

L2TP 測試隔離掛載、網路與 PID 命名空間，透過真實 PPP IPCP 驗證 DNS 下發，檢查自訂 TCP DNS、同節點 DoH 回退及用戶端 UDP/TCP DNS 查詢，並驗證雙固定出口。單一及雙上游中斷時，HTTPS 與未快取 DNS 請求須失敗，PPP 維持連線。另設可直接到達且憑證驗證成功的 HTTPS 出口作正向對照；故障與 TUN 消失期間，其出站封包計數須維持零。也檢查 UDP 主動拒絕、程序恢復及規則修復。瀏覽器測試涵蓋桌面、390/320 像素、語言切換與未儲存表單；驗證測試使用真實後端及暫存資料，涵蓋登入、工作階段保持與登出。頁面測試不能取代 Linux 資料路徑測試。

額外模式需要 strongSwan/starter、conntrack 及核心 XFRM、連線追蹤區與 NAT INPUT 支援。`ipsec` 驗證無 NAT 路由器的用戶端（仍強制 NAT-T）；`ipsec-nat` 使用不同轉換後位址；`ipsec-shared-nat` 共用公網位址、來源埠分別為 1701/1702；`ipsec-shared-nat-1701` 同時共用公網位址及來源埠 1701。均使用正式設定與 updown 輔助程式，驗證 DNS、各節點固定出口、UDP allow/reject-quic、上游/TUN 故障及直連出站計數為零。相同埠模式還延遲 updown 重現早到封包、線上修復防火牆並刪除回包標記、輪換 CHILD_SA，並讓一個用戶端斷線重撥，核對另一用戶端不受影響、退役連線追蹤區為空。入站和出站防護缺失必須被偵測並修復。外部節點探測單獨執行；Linux 對端通過不代表原生 Windows/macOS 已驗證。

相同埠測試另將分配計數設為 65,536，執行四輪端點回收，共新增七次真實重撥，其中三輪為雙用戶端並發。保留真實的 30 秒隔離期，由正式 updown 自動完成回收。殘留 UDP socket 或控制查詢失敗必須阻止重用，舊端點回包必須被出站防護攔截；單用戶端回收期間持續探測另一用戶端的固定出口。每輪複核 DNS、UDP 策略、SOCKS 身分及 ESP，隨後繼續執行上游/TUN 中斷與直連計數為零的故障測試。Python 回歸涵蓋 16 個並發程序分配新舊端點、45,540 次模擬生命週期、不完整/變化的全域快照、半開隧道、可恢復的中斷記錄及查詢失敗。長迴圈中的核心觀察使用模擬，不代表進行了 45,540 次真實 VPN 撥號。
