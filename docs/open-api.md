# API mở — lấy dữ liệu giao thông (chỉ đọc)

Dành cho các hệ thống khác lấy dữ liệu về để lập báo cáo tổng thể tình hình giao thông.
Ba loại dữ liệu, mỗi loại lấy được **theo khoảng thời gian** hoặc **dữ liệu hiện tại (live)**.

| Endpoint | Dữ liệu |
|---|---|
| `GET /api/open/v1/incidents`  | Sự cố giao thông |
| `GET /api/open/v1/jam-points` | Các điểm JamFactor (điểm ùn tắc) |
| `GET /api/open/v1/tti-routes` | Các tuyến TTI (thời gian di chuyển) |
| `GET /api/open/v1/ping`       | Kiểm tra khóa API |

Địa chỉ gốc: `https://dieuhanh.utmc.io.vn` (ví dụ: `https://dieuhanh.utmc.io.vn/api/open/v1/incidents?live=1`).

## 1. Xác thực

Mỗi hệ thống được cấp một **khóa API** riêng. Quản trị viên tạo khóa tại
**Admin → Tích hợp đẩy dữ liệu → Thêm**, với **Đường dẫn cho phép** là `/api/open/v1`
(khóa hiển thị một lần khi tạo; có thể xem lại bằng mật khẩu quản trị, và có thể tắt/xóa bất cứ lúc nào).

Gửi khóa trong mỗi yêu cầu, một trong hai cách:

```
X-API-Key: <khóa>
Authorization: Bearer <khóa>
```

- Chỉ chấp nhận `GET`.
- Nhập sai khóa nhiều lần liên tiếp từ cùng một địa chỉ IP sẽ bị khóa tạm thời (HTTP 429, có `Retry-After`).
- Giới hạn **120 yêu cầu/phút** cho mỗi khóa (HTTP 429 nếu vượt).

## 2. Chọn dữ liệu: khoảng thời gian hay live

Mọi endpoint dữ liệu nhận **một trong hai**:

| Tham số | Ý nghĩa |
|---|---|
| `from=…&to=…` | Dữ liệu trong khoảng thời gian (cả hai bắt buộc) |
| `live=1` | Dữ liệu hiện tại / lần có dữ liệu gần nhất |

Không gửi cả hai cùng lúc, và phải gửi một trong hai (nếu không: HTTP 400).

**Định dạng thời gian** (giờ Việt Nam, UTC+7): `YYYY-MM-DD`, `YYYY-MM-DD HH:MM[:SS]`, hoặc RFC3339
(ví dụ `2026-12-01T08:00:00+07:00`). Một `to` chỉ có ngày nghĩa là **hết ngày đó** (`to=2026-12-07` gồm cả 07/12).

**Độ dài khoảng tối đa:** `incidents` 366 ngày; `jam-points` và `tti-routes` 31 ngày
(muốn lấy dài hơn thì gọi nhiều lần, mỗi lần một đoạn).

**Phân trang** (tùy chọn): `limit` (mặc định 1000, tối đa 50000) và `offset` (mặc định 0).
Dùng `total` trong kết quả để biết còn bao nhiêu.

## 3. Khung kết quả

```json
{
  "mode": "range",                       // "range" | "live"
  "generated_at": "2026-12-11T10:00:00+07:00",
  "from": "2026-12-01T00:00:00+07:00",   // chỉ có ở mode range
  "to":   "2026-12-07T23:59:59.999+07:00",
  "total": 342,                          // số mục khớp, trước khi phân trang
  "count": 342,                          // số mục trong phản hồi này
  "limit": 1000,
  "offset": 0,
  "data": [ ... ]
}
```

Lỗi luôn có dạng JSON:

```json
{ "error": { "code": "range_too_large", "message": "the range may span at most 31 days; ..." } }
```

| HTTP | `code` | Nguyên nhân |
|---|---|---|
| 400 | `missing_parameter` / `invalid_time` / `invalid_range` / `range_too_large` / `bad_request` / `invalid_limit` / … | Tham số sai |
| 401 | `missing_api_key` / `invalid_api_key` | Thiếu hoặc sai khóa (hoặc khóa không được phép cho đường dẫn này) |
| 405 | `method_not_allowed` | Không phải GET |
| 429 | `rate_limited` | Quá nhiều lần sai khóa, hoặc vượt giới hạn yêu cầu |

## 4. `GET /api/open/v1/incidents` — sự cố giao thông

Tham số thêm: `category` (thể loại, ví dụ `Va chạm`), `unit` (đơn vị).

- **Khoảng thời gian:** các sự cố có `time` trong khoảng, cũ → mới.
- **Live:** mọi sự cố **chưa kết thúc** (`status = "open"`), mới → cũ, bất kể ngày.

```json
{ "id": "9f3a…", "time": "2026-12-10T17:42:00+07:00", "category": "Va chạm", "severity": 2,
  "content": "Va chạm giữa xe máy và ô tô", "unit": "ĐỘI CSGT AN SƯƠNG",
  "location": "Quốc lộ 22", "note": "", "lat": 10.8412, "lng": 106.6051,
  "congestion_risk_point": true, "time_slot": "Cao điểm chiều",
  "status": "resolved", "end_time": "2026-12-10T18:20:00+07:00" }
```

`severity` (1–4), `lat`/`lng`, `end_time` chỉ có khi đã được nhập. `status`: `open` (đang xử lý) hoặc `resolved`.

## 5. `GET /api/open/v1/jam-points` — điểm JamFactor

Tham số thêm: `type` = `persistent` (mặc định — các điểm ùn kéo dài, giống bản đồ điều hành)
hoặc `filtered` (mọi điểm vượt ngưỡng ùn trong lần quét); `min_jf` (0–10, chỉ lấy điểm có JamFactor ≥ giá trị này).

- **Khoảng thời gian:** mỗi phần tử của `data` là **một lần quét** (chu kỳ quét cấu hình trong hệ thống); `limit`/`offset` phân trang theo lần quét.
- **Live:** `data` có đúng một phần tử — lần quét gần nhất (hoặc rỗng nếu chưa từng có dữ liệu).

```json
{ "scanned_at": "2026-12-11T09:45:00+07:00",
  "points": [ { "lat": 10.80, "lng": 106.71, "jam_factor": 8.6, "label": "Ngã tư Hàng Xanh", "area": "Bình Thạnh", "region": "TP.HCM" } ] }
```

`jam_factor` từ 0 (thông thoáng) đến 10 (tắc nghẽn); từ 8 trở lên là ùn nghiêm trọng.
`members` (số lần đo gộp lại) chỉ có với `type=filtered`.

## 6. `GET /api/open/v1/tti-routes` — tuyến TTI

Tham số thêm: `route_id` (chỉ một tuyến).

- **Khoảng thời gian:** các lần đo trong khoảng, cũ → mới (mỗi tuyến được đo theo chu kỳ cấu hình).
- **Live:** lần đo **gần nhất của mỗi tuyến** (tìm lùi tối đa 7 ngày).

`data` là các lần đo; `routes` là thông tin các tuyến liên quan:

```json
{ "data": [ { "timestamp": "2026-12-11T09:45:00+07:00", "route_id": "ab12…", "route_name": "Trường Chinh đi vào",
              "length_m": 4170, "duration_sec": 520, "base_sec": 440, "delay_sec": 80, "tti": 1.18, "los": "B" } ],
  "routes": [ { "id": "ab12…", "name": "Trường Chinh đi vào", "origin": "10.80,106.64", "destination": "10.82,106.66",
                "gis_layer_id": "…", "gis_feature_id": "…", "direction": "forward" } ] }
```

- `tti` = thời gian đi thực tế / thời gian đi khi thông thoáng (`duration_sec / base_sec`); càng lớn càng ùn.
- `los` = mức phục vụ A–F theo các ngưỡng TTI đang cấu hình trong hệ thống.
- `origin`, `destination`, `waypoints`: toạ độ `"vĩ độ,kinh độ"`.

## 7. Ví dụ

```bash
KEY=…   # khóa API được cấp

# Sự cố tuần qua
curl -H "X-API-Key: $KEY" "https://dieuhanh.utmc.io.vn/api/open/v1/incidents?from=2026-12-04&to=2026-12-10"

# Các sự cố đang mở
curl -H "X-API-Key: $KEY" "https://dieuhanh.utmc.io.vn/api/open/v1/incidents?live=1"

# Điểm ùn hiện tại, chỉ JamFactor ≥ 7
curl -H "X-API-Key: $KEY" "https://dieuhanh.utmc.io.vn/api/open/v1/jam-points?live=1&min_jf=7"

# TTI của một tuyến trong 7 giờ sáng ngày 10/12
curl -H "X-API-Key: $KEY" "https://dieuhanh.utmc.io.vn/api/open/v1/tti-routes?route_id=ab12&from=2026-12-10%2007:00&to=2026-12-10%2008:00"
```

## 8. Ghi chú vận hành

- Dữ liệu chỉ có từ khi hệ thống bắt đầu thu thập; ngoài khoảng đó, kết quả rỗng (`total: 0`) chứ không phải lỗi.
- Tên người nhập/xử lý sự cố không được trả ra.
- Thời điểm và địa chỉ IP của lần dùng gần nhất của mỗi khóa hiển thị ở Admin → Tích hợp.
- Nếu hệ thống bật **chặn truy cập từ ngoài Việt Nam** (Admin → bảo mật), máy gọi API phải có IP Việt Nam hoặc thuộc mạng nội bộ/VPN; ngược lại sẽ bị chặn trước cả bước kiểm tra khóa.
