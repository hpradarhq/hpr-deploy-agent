# Runtime `exe`: cập nhật app chạy thẳng (không Docker)

Dùng cho app native trên Windows/Linux, ví dụ TRCKFLO (`trckflo.exe` + `bin\*.exe`).
Ví dụ cấu hình: [`examples/trckflo.json`](../examples/trckflo.json).

## Luồng

```text
desired {git_sha, image_tag}
  → Pull: tải asset của release image_tag + file .sha256, kiểm sha256
          giải nén vào cache_dir/releases/<tag>  (đã có trong cache thì bỏ qua)
  → Apply: dừng app → chép file đè lên install_dir (file cũ chép sang cache_dir/previous)
          → chạy lại app
  → /healthz báo đúng git_sha → ACCEPT
  → sai → rollback: chép bản đã chấp nhận trước đó (lấy từ cache) → chạy lại → kiểm /healthz
```

- Chỉ file có trong asset bị ghi đè. `config.yaml`, `secrets.yaml`, `data\`, `models\`, `lib\` giữ nguyên.
- Asset `.zip`: mọi file trong zip, đường dẫn tương đối. Từ chối đường dẫn tuyệt đối, `..`, symlink, tên lạ.
- Asset một file (`.exe`): cần `exe_name`.
- `cache_dir/previous` giữ các file vừa bị thay, để khôi phục tay nếu cần.

## Cấu hình `runtime`

| Trường | Ý nghĩa |
|---|---|
| `type` | `exe` |
| `install_dir` | Thư mục app, đường dẫn tuyệt đối |
| `cache_dir` | Mặc định `install_dir\.deploy-agent` |
| `github_repo` + `asset_name` | Release GitHub (repo private được); `asset_name` có `{tag}`, `{sha}` |
| `asset_url` | Thay cho `github_repo`: URL https, file sha256 ở `asset_url + ".sha256"` |
| `token_env` | Tên biến môi trường chứa GitHub token (chỉ cần quyền đọc Contents của repo) |
| `service` | Tên Windows service / systemd unit: dùng `Stop-Service`/`Start-Service` hoặc `systemctl` |
| `stop_command`, `start_command` | Thay cho `service`: lệnh dạng mảng, chạy không qua shell |

Release phải có 2 asset: `<asset_name>` và `<asset_name>.sha256` (`<hex>` hoặc `<hex>  <tên file>`).

## Lưu ý trên Windows

- Task Scheduler của `install-windows.ps1` chạy bằng `SYSTEM`. Token GitHub phải đặt ở biến môi trường cấp máy.
- App nào lấy bí mật bằng DPAPI theo user (như `Start-TF.ps1` của TRCKFLO) sẽ không đọc được khi chạy bằng `SYSTEM`.
  Chọn một: chạy app thành Windows service, hoặc cho task của agent chạy bằng đúng user đó.
- Lần cập nhật đầu tiên chỉ rollback tự động được nếu bản đang chạy là một release có trên GitHub
  (`/healthz` báo `image_tag` là tag đó). Bản build tay thì dùng `cache_dir/previous` để khôi phục.
