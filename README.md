# Virtual ESC/POS Printer

Máy in nhiệt ảo đa nền tảng (Go, không cần cài thư viện ngoài) kèm **Bảng điều khiển Web** chạy realtime để test các ứng dụng POS (như EasyPOS, Tool in PC) mà **không tốn giấy**.

## Tính năng MVP
- Lắng nghe đồng thời nhiều máy in ảo qua **TCP RAW** (mặc định: `:9100` Bill, `:9101` Bếp, `:9102` Tem/Bar) — thêm/bật/tắt/xoá ngay trên Web UI.
- Giải mã ảnh raster **`GS v 0`** (ghép nhiều band thành 1 phiếu PNG duy nhất), nhận diện lệnh cắt **`GS V`**, mở két **`ESC p`**, và bỏ qua chuỗi byte xả **`0x00`** (`PrintDirtyStore`).
- Giả lập trạng thái / lỗi thời gian thực qua **`DLE EOT 1..4`**:
  - Bình thường (`OK`)
  - Hết giấy (`0x72`)
  - Sắp hết giấy (`0x1E`)
  - Mở nắp (`0x16`)
  - Ngoại tuyến (từ chối TCP)
  - Đứt TCP giữa chừng (sau ~8 KB)
  - Không trả lời `DLE EOT`
- **Độ trễ in** (`0 – 8000 ms`) để test hàng đợi đa máy (`PrinterJobGate`, `LanPrintFlagGate` UDP).
- Tự gắn cảnh báo **`TRÙNG ẢNH`** (trùng hash trong 15s) và **`ẢNH TRẮNG`**, xem zoom & tải PNG.

## Tải về chạy ngay (khuyên dùng cho QA — không cần cài Go)
Tải file theo hệ điều hành tại **[GitHub Releases (Latest)](https://github.com/nhanHai1998/virtual_escpos_printer/releases/latest)**:
- **Windows:** tải `virtual-printer-win-amd64.exe` → **bấm đúp là chạy** (tự mở trình duyệt).
- **macOS (Apple Silicon):** tải `virtual-printer-mac-arm64` → mở Terminal:
  ```bash
  chmod +x ~/Downloads/virtual-printer-mac-arm64 && ~/Downloads/virtual-printer-mac-arm64
  ```
- **Linux:** tải `virtual-printer-linux-amd64` → `chmod +x virtual-printer-linux-amd64 && ./virtual-printer-linux-amd64`.

## Chạy từ mã nguồn (dành cho Dev)
```bash
go run .
```
Mặc định:
- Web Control Panel: `http://localhost:8088`
- Cổng máy in ảo: `9100` (Bill), `9101` (Bếp), `9102` (Tem/Bar)

Đổi port nếu cần:
```bash
go run . -web 8090 -base-port 9200
```

## Kết nối từ EasyPOS
1. Đảm bảo điện thoại/máy POS cùng mạng Wi-Fi với máy tính chạy tool.
2. Mở Web UI, bấm vào **IP LAN** trên thanh tiêu đề để copy.
3. Trong EasyPOS, thêm máy in LAN với địa chỉ `<IP>:<port>` (vd `192.168.1.10:9100`).
4. Bấm in — ảnh phiếu thực tế hiện ngay trên Web UI.

## Build file chạy cho Mac / Windows / Linux / Raspberry Pi
```bash
# macOS (Apple Silicon)
GOOS=darwin GOARCH=arm64 go build -o dist/virtual-printer-mac-arm64 .

# macOS (Intel)
GOOS=darwin GOARCH=amd64 go build -o dist/virtual-printer-mac-amd64 .

# Windows (PowerShell)
$env:GOOS="windows"; $env:GOARCH="amd64"; go build -o dist/virtual-printer-win-amd64.exe .

# Windows (build từ macOS / Linux)
GOOS=windows GOARCH=amd64 go build -o dist/virtual-printer-win-amd64.exe .

# Linux (64-bit)
GOOS=linux GOARCH=amd64 go build -o dist/virtual-printer-linux-amd64 .

# Raspberry Pi (ARM64)
GOOS=linux GOARCH=arm64 go build -o dist/virtual-printer-linux-arm64 .
```

## Test
```bash
go test ./...
```
