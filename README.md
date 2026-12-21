# TeleS3 — Telegram ustidagi S3 server

TeleS3 Amazon S3 API'sini taqdim etadigan Linux server. Fayllar o'zingizning
Telegram akkauntingizdagi **yopiq kanalda** saqlanadi. Har qanday S3 klienti
(AWS SDK, boto3, MinIO `mc`, rclone) unga oddiy S3 kabi ulanadi.

> **MegaS3** — xuddi shu S3 server, lekin fayllar Telegram o'rniga bir yoki bir nechta
> MEGA (mega.nz) akkauntida saqlanadi: `go build ./cmd/megas3`. Qo'llanma: [docs/megas3.md](docs/megas3.md).

## Qanday ishlaydi

```
S3 klient ──HTTP──► teles3 serve ──MTProto──► Telegram
                       │                       ├─ "TeleS3 Storage" kanali (asosiy akkaunt)
                       │                       ├─ yordamchi akkauntlar (yuklash va yuklab olishni tezlatadi)
                       │                       └─ "TeleS3 Backup" kanallari (har bir akkauntda bittadan)
                       └─ meta.db (SQLite): bucket/kalit → Telegram xabarlari
```

- Har bir obyekt bo'laklarga (sukut bo'yicha 512 MB) bo'linib, kanalga hujjat sifatida yuklanadi.
- **Hech narsa serverga to'liq yuklab olinmaydi.** GET so'rovi kelganda kerakli bayt oralig'i
  Telegram'dan 4 MB'lik oynalar bilan olinadi va darhol klientga uzatiladi. Video pleyer
  istalgan joyga sakray oladi (HTTP Range). Bir nechta bo'lakdan iborat katta fayllar ham
  birlashtirishni kutmasdan ketma-ket oqim bilan beriladi.
- Oynalar akkauntlar o'rtasida taqsimlanadi: qaysi akkaunt bo'shasa, keyingi oynani o'sha
  oladi, shuning uchun tez akkaunt ko'proq ishlaydi. Bitta akkaunt xato bersa, o'sha oyna
  keyingi akkauntdan olinadi.
- Telegram har bir akkauntning yuklash tezligini cheklaydi (o'lchovda ~18 MB/s). Shuning uchun
  bo'laklar asosiy va yordamchi akkauntlar o'rtasida taqsimlab yuklanadi: 3 ta akkaunt ≈ 3 barobar.
  Bu multipart yuklashda (mc, boto3, AWS SDK parallel qism yuboradi) ishlaydi; bitta oddiy PUT
  ketma-ket keladi va bitta akkaunt tezligida qoladi. Yordamchilarga kanalga yozish huquqini
  asosiy akkaunt avtomatik beradi.
- Yuklash ham oqim bilan: so'rov tanasi diskka yozilmasdan Telegram'ga uzatiladi. MD5/SHA256
  va imzolar yo'l-yo'lakay tekshiriladi.
- Metadata bazasi (`meta.db`) har 10 daqiqada (o'zgarish bo'lsa) Telegram kanallariga
  zaxiralanadi va pin qilinadi.

## Tez o'rnatish: `teles3 setup`

Go 1.24+ kerak:

```bash
git clone <repo> teles3 && cd teles3
go build -o teles3 ./cmd/teles3
sudo ./teles3 setup
```

Terminalda o'rnatish ustasi ochiladi: API ID/hash, manzil, S3 kalitlari (avtomatik yaratiladi),
Telegram'ga kirish (raqam, kod, 2FA parol) — hammasi formada, fayllarni qo'lda ochish shart emas.
`root` sifatida systemd bor serverda u to'liq xizmat o'rnatadi: `teles3` foydalanuvchisi,
`/var/lib/teles3`, `/etc/teles3/teles3.env`, `/usr/local/bin/teles3`, systemd xizmati va
ishga tushiradi. Oddiy foydalanuvchida sozlamalar `~/.config/teles3/teles3.env` ga yoziladi.

Keyin `teles3` (yoki `teles3 setup`) **boshqaruv paneli**ni ochadi: holat, ulanish ma'lumotlari
(mc / aws / boto3 buyruqlari tayyor), yordamchi va zaxira akkauntlar, ochiq joylar, sozlamalar,
S3 kalitlarini yangilash, serverni qayta ishga tushirish va loglar.

Quyidagi bo'limlar xuddi shuni qo'lda qilish yo'lini tushuntiradi.

## 1. Telegram API kaliti

<https://my.telegram.org> → *API development tools* → `api_id` va `api_hash` oling.

## 2. Sozlamalar

Sozlamalar faylda turadi va dastur uni o'zi o'qiydi: serverda `/etc/teles3/teles3.env`, aks holda
`~/.config/teles3/teles3.env` (yoki `TELES3_CONFIG` ko'rsatgan fayl). Muhit o'zgaruvchilari fayldan ustun.
Namuna: [`deploy/teles3.env.example`](deploy/teles3.env.example).

| O'zgaruvchi | Sukut | Ma'nosi |
|---|---|---|
| `TELES3_API_ID`, `TELES3_API_HASH` | — | my.telegram.org kaliti (majburiy) |
| `TELES3_ACCESS_KEY`, `TELES3_SECRET_KEY` | — | S3 kirish kalitlari (majburiy, secret ≥ 16 belgi) |
| `TELES3_LISTEN` | `127.0.0.1:9000` | Tinglash manzili |
| `TELES3_DATA_DIR` | `~/.local/share/teles3` | Sessiyalar va `meta.db` |
| `TELES3_REGION` | `us-east-1` | S3 region nomi |
| `TELES3_PRIMARY_ACCOUNT` | `main` | Kanal egasi, yuklashni bajaradi |
| `TELES3_HELPER_ACCOUNTS` | — | Vergul bilan: yuklash va yuklab olishga yordam beruvchi akkauntlar. Qulayrog'i: `teles3 helper add` |
| `TELES3_BACKUP_ACCOUNTS` | — | Vergul bilan: faqat zaxira saqlovchi akkauntlar. Qulayrog'i: `teles3 backup add` |
| `TELES3_CHANNEL_TITLE` | `TeleS3 Storage` | Asosiy kanal nomi |
| `TELES3_BACKUP_CHANNEL_TITLE` | `TeleS3 Backup` | Zaxira kanallari nomi |
| `TELES3_CHUNK_SIZE_MB` | `512` | Bitta Telegram hujjatining eng katta hajmi (1–2000) |
| `TELES3_DOWNLOAD_WINDOWS` | akkauntlar × 12 (≤ 24) | Bitta o'qishda parallel 4 MB oynalar soni (har biri RAM'da 4 MB) |
| `TELES3_MAX_UPLOADS` | `4` | Har bir akkaunt bir vaqtda yuklaydigan bo'laklar |
| `TELES3_UPLOAD_THREADS` | kutubxona sukuti | Bitta yuklashdagi parallel qismlar |
| `TELES3_BACKUP_INTERVAL` | `10m` | Metadata zaxirasi oralig'i (`0` — o'chirish) |
| `TELES3_PUBLIC_URL` | `http://LISTEN` | `presign` havolalari uchun tashqi manzil |
| `TELES3_DOMAIN` | — | Virtual-host uslubi uchun domen (`bucket.DOMAIN`) |
| `TELES3_CORS_ORIGINS` | — | Brauzer ilovalari uchun ruxsat etilgan originlar (`*` — hammasi) |
| `TELES3_INBOX_BUCKET` | `inbox` | Kanalga qo'lda tashlangan fayllar tushadigan bucket; bo'sh qiymat (`TELES3_INBOX_BUCKET=`) o'chiradi |
| `TELES3_TLS_CERT`, `TELES3_TLS_KEY` | — | HTTPS uchun sertifikat (ixtiyoriy) |
| `TELES3_LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |
| `TELES3_BACKUP_READS` | `false` | `true`: zaxira akkauntlar ham yuklab olishda qatnashadi. `false`: faqat nusxa saqlaydi, asosiy kanal fayl bera olmasagina ishlatiladi |
| `TELES3_BACKEND` | `telegram` | `disk` — Telegram'siz lokal sinov rejimi |

## 3. Akkauntlarga kirish

Har bir akkaunt uchun bir marta (kod Telegram'ga keladi):

```bash
teles3 login main        # asosiy akkaunt
teles3 login helper1     # yordamchi (ixtiyoriy)
teles3 login backup1     # zaxira (ixtiyoriy)
```

Sessiyalar `DATA_DIR/accounts/<nom>/session.json` da saqlanadi (`0600`). Bu fayllar
akkauntga to'liq kirish beradi: ularni hech kimga bermang.

## 4. Ishga tushirish

```bash
teles3 serve
```

Birinchi ishga tushishda:
- asosiy akkauntda `TeleS3 Storage` yopiq kanali yaratiladi;
- yordamchi va zaxira akkauntlar taklif havolasi orqali shu kanalga avtomatik qo'shiladi;
- **har bir akkauntda** (asosiy, yordamchi, zaxira) o'zining `TeleS3 Backup` kanali yaratiladi.

systemd bilan: [`deploy/teles3.service`](deploy/teles3.service).

## Boshqaruv buyruqlari

Serverda [`deploy/teles3-admin.sh`](deploy/teles3-admin.sh) ni `/usr/local/sbin/teles3` ga
o'rnating: shunda root shell'dan yozilgan `teles3 ...` buyruqlari xizmat foydalanuvchisi nomidan,
`/etc/teles3/teles3.env` sozlamalari bilan ishlaydi.

```bash
teles3 status                     # server, akkauntlar, bucketlar, ochiq joylar, oxirgi zaxira
teles3 helper                     # yordamchi akkauntlar
teles3 helper add helper2         # qo'shish (sessiya bo'lmasa, shu yerning o'zida login)
teles3 helper rm helper2          # olib tashlash (uning fayllari o'qilaveradi)
teles3 backup add backup1         # faqat zaxira saqlovchi akkaunt (ls / rm ham bor)
systemctl restart teles3          # helper/backup o'zgarishlari restartdan keyin kuchga kiradi
```

## Ochiq (public) fayllar

Bucket, papka yoki faylni ochiq qilsangiz, u **havolasiz, muddatsiz** o'qiladi:
`https://s3.example.uz/media/videos/kino.mp4`. Faqat o'qish ochiladi: yozish, o'chirish va
boshqa bucketlar yopiqligicha qoladi. Restart kerak emas.

Kompyuterdan `mc` bilan:

```bash
mc anonymous set download teles3/media/videos/   # papka (oxiridagi / muhim)
mc anonymous set download teles3/media/kino.mp4  # bitta fayl
mc anonymous set download teles3/media           # butun bucket
mc anonymous set none teles3/media/videos/       # yopish
mc anonymous list teles3/media                   # nimalar ochiq
mc anonymous links --recursive teles3/media      # ochiq fayllar havolalari
```

Yoki serverda xuddi shu narsani `teles3` bilan (ikkalasi bitta qoidani o'zgartiradi):

```bash
teles3 public add media/videos/
teles3 public rm media/videos/
teles3 public                     # ro'yxat
```

`mc anonymous set upload|public` rad etiladi: anonim yozish har kimga akkauntingizni to'ldirish
imkonini berardi. Ochiq fayllarning barcha trafigi Telegram akkauntlaringiz orqali o'tadi:
juda ko'p tomoshabin bo'lsa sekinlashadi. Faqat tarqatishga huquqingiz bor fayllarni oching.

## 5. Ulanish

Endpoint: `http://SERVER:9000`, path-style manzil, region `us-east-1`.

Python (boto3):

```python
import boto3
from botocore.config import Config
s3 = boto3.client("s3", endpoint_url="http://127.0.0.1:9000",
                  aws_access_key_id="...", aws_secret_access_key="...",
                  region_name="us-east-1",
                  config=Config(signature_version="s3v4", s3={"addressing_style": "path"}))
s3.create_bucket(Bucket="videos")
s3.upload_file("film.mp4", "videos", "kino/film.mp4")
url = s3.generate_presigned_url("get_object", Params={"Bucket": "videos", "Key": "kino/film.mp4"}, ExpiresIn=3600)
```

Node.js (AWS SDK v3): `new S3Client({ endpoint: "http://127.0.0.1:9000", region: "us-east-1", forcePathStyle: true, credentials: {...} })`.

MinIO klienti: `mc alias set t3 http://127.0.0.1:9000 ACCESS SECRET`.

### Video havolasi

```bash
teles3 presign -expires 2h videos/kino/film.mp4
```

Havola ochilmaguncha Telegram'dan hech narsa olinmaydi. Pleyer havolani ochganda, faqat
so'ralgan qism Telegram'dan olinadi va oqim bilan uzatiladi.


### Yuklash havolasi (PUT yoki POST)

Kalitsiz odam yoki brauzer fayl yuklashi uchun:

```bash
teles3 presign -method PUT -expires 24h media/kino.mp4     # PUT havola: curl -T kino.mp4 "<havola>"
mc share upload --expire 24h teles3/media/kino.mp4         # POST forma: mc tayyor curl buyrug'ini beradi
```

POST (brauzer formasi) uchun SDK'lar `generate_presigned_post` / `createPresignedPost` beradi:
SigV4 va boto3'ning sukutdagi SigV2 imzosi, `content-length-range`, `starts-with`, `${filename}`,
`success_action_status`/`success_action_redirect` qo'llanadi. Formadagi fayl hajmi oldindan
noma'lum bo'lgani uchun 16 MB'lik bo'laklar bilan (xotirada bittadan) Telegram'ga yuboriladi.
Brauzerdan yuklash uchun `TELES3_CORS_ORIGINS` ga sayt manzilini yozing.
## Kanalga fayl tashlash (inbox)

"TeleS3 Storage" kanaliga Telegram'dan fayl, video yoki rasm tashlasangiz yoki boshqa chatdan **forward** qilsangiz, u bir necha soniyada `inbox` bucketida paydo bo'ladi. Fayl qayta yuklanmaydi va yuklab olinmaydi: obyekt shu xabarga ishora qiladi, shuning uchun 2 GB'lik video ham darhol tayyor bo'ladi. Stream va oxiriga o'tkazish oddiy fayllardagidek ishlaydi.

- **Nomi:** fayl nomi saqlanadi. Bir xil nom bo'lsa, `kino (2).mp4` bo'ladi. Oddiy rasm `photo_<xabar>.jpg` bo'ladi, eng katta o'lchami olinadi; asl sifat uchun rasmni "fayl sifatida" yuboring.
- **Izoh (caption):** `x-amz-meta-caption` metadatasida, percent-encoding bilan (`decodeURIComponent` / `urllib.parse.unquote`). Xabar raqami `x-amz-meta-telegram-message` da turadi.
- **O'chirish ikki tomonlama:** Telegram'da xabarni o'chirsangiz, obyekt S3'dan o'chadi; S3'dan o'chirsangiz, xabar kanaldan o'chadi.
- **ETag** faylning MD5 emas, Telegram fayl ID'sidan olingan: faylni yuklamasdan MD5 ni bilib bo'lmaydi.
- **Chegara:** Telegram ilovasidan bitta fayl 2 GB (Premium 4 GB).
- Server o'chiq paytda tashlangan fayllar ishga tushganda qo'shiladi. Dasturning o'z xabarlari (`blob-*.bin`, `teles3-meta-*.db`) e'tiborga olinmaydi, bu nomlarni o'zingiz ishlatmang.

## Kanal buyruqlari

"TeleS3 Storage" kanalida mc uslubidagi buyruqlar ishlaydi. Faylga **reply** qilib yozilsa buyruq o'sha
faylga qo'llanadi, aks holda yo'l yoziladi (`bucket/papka/fayl`, bo'shliqli nomlar qo'shtirnoqda).
Javob shu xabarga reply bo'lib keladi. To'liq ro'yxat: `help`.

| Buyruq | Misol |
|---|---|
| `stat` | reply: `stat` · `stat inbox/kino.mp4` |
| `ls`, `du` | `ls` · `ls inbox/` · `du anime/` |
| `share download` | reply: `share download 24h` (sukut 7 kun) |
| `share upload` | `share upload tgtest/yangi.mp4` (PUT havola) |
| `public`, `private` | reply: `public` · `public media/videos/` · `anonymous set download\|none ...` · `anonymous list` |
| `cp`, `mv` | reply: `cp media/videos/` · `mv -r inbox/eski/ media/arxiv/` (qayta yuklamasdan) |
| `rm` | reply: `rm` · `rm -r --force inbox/eski/` |
| `mb`, `rb` | `mb media` · `rb media` · `rb --force media` |

Kanalga faqat siz va yordamchi akkauntlar yoza oladi, shuning uchun buyruqlar ham faqat sizdan qabul qilinadi.

## Zaxira va tiklash

- **Fayllar:** har bir akkaunt (asosiy, yordamchi va faqat zaxira uchun qo'shilganlar) har bir
  faylni o'zining `TeleS3 Backup` kanaliga **forward** qiladi (Telegram ichida nusxa, qayta
  yuklash yo'q). Fayl S3'dan o'chirilsa, nusxalari ham o'chiriladi. Nusxalar o'qishda ham qatnashadi.
- **Metadata:** `meta.db` nusxasi asosiy va barcha zaxira kanallarida pin qilib saqlanadi.

| Vaziyat | Nima qilinadi |
|---|---|
| Server diski yo'qoldi | `teles3 login main` → `teles3 restore` → `teles3 serve` |
| Asosiy akkaunt bloklandi | Istalgan yordamchi yoki zaxira akkaunt bilan: `teles3 restore -from helper1` (yoki mavjud bazada) → `teles3 promote helper1` → `TELES3_PRIMARY_ACCOUNT=helper1` qilib, uni `teles3 helper rm helper1` bilan ro'yxatdan olib tashlang → `teles3 serve` |

`promote` zaxira kanalini yangi asosiy kanalga aylantiradi. Boshqa zaxira akkauntlar
yangi kanalga keyingi ishga tushishda avtomatik qo'shiladi.

## Qo'llanadigan S3 amallari

- **Bucket:** Create, Delete, Head, List, GetBucketLocation, GetBucketVersioning (o'chiq),
  GetBucketAcl, Get/Put/DeleteBucketPolicy (faqat anonim o'qish). CORS, lifecycle, encryption, website, tagging va boshqalar uchun
  GET so'rovi "sozlanmagan" deb javob beradi.
- **Obyekt:** Put, Get (Range, `partNumber`, `If-*` shartlari, `response-*` almashtirishlar),
  Head, Delete, DeleteObjects, Copy (qayta yuklamasdan), Get/Put/Delete tagging, GetObjectAcl,
  shartli yozish (`If-None-Match: *`).
- **Ro'yxat:** ListObjects v1/v2 (prefix, delimiter, sahifalash, `encoding-type=url`),
  ListObjectVersions (har bir obyekt bitta `null` versiya).
- **POST Object** (brauzer formasi, presigned POST).
- **Multipart:** Create, UploadPart, UploadPartCopy, Complete, Abort, ListParts, ListMultipartUploads.
- **Autentifikatsiya:** SigV4 (header, presigned URL, `aws-chunked` signed/unsigned, trailer
  checksum'lar), SigV2 (header va presigned). Checksum'lar: CRC32, CRC32C, CRC64NVME, SHA1, SHA256.

**Qo'llanmaydi:** versioning, Object Lock, anonim yozish va boshqa foydalanuvchilarga ACL
(server bitta kalit juftligi bilan ishlaydi), lifecycle, replication, SSE-KMS/SSE-C, S3 Select.
Bunday so'rovlarga `NotImplemented` qaytadi.

## Cheklovlar va xavfsizlik

- Bitta PUT yoki bitta part ≤ 5 GB (S3 bilan bir xil), obyekt ≤ 5 TB.
- Telegram'dagi ma'lumotlar **shifrlanmagan**. Kanal yopiq, lekin maxfiy fayllarni klient
  tomonida shifrlang.
- Telegram'ni katta fayl ombori sifatida ishlatish akkauntning cheklanishiga olib kelishi
  mumkin. Asosiy shaxsiy akkauntingizni emas, alohida akkauntlarni ishlating.
- Tezlik Telegram limitlari va akkauntlar soniga bog'liq: Premium bo'lmagan akkauntlarda
  yuklab olish tezligi cheklangan.
- Server sukut bo'yicha faqat `127.0.0.1` da tinglaydi. Internetga chiqarsangiz, HTTPS
  (`TELES3_TLS_*` yoki nginx/Caddy) va kuchli secret key ishlating.
- Kanallardagi xabarlarni qo'lda o'chirmang yoki tahrirlamang.

## Sinov rejimi (Telegram'siz)

```bash
TELES3_BACKEND=disk TELES3_ACCESS_KEY=test TELES3_SECRET_KEY=testsecret123456 teles3 serve
```

## Testlar

```bash
go test ./...
```
