# MegaS3 — MEGA ustidagi S3 server

MegaS3 Amazon S3 API'sini taqdim etadigan server (TeleS3 bilan bitta repoda: `cmd/megas3`). Fayllar bir yoki bir nechta
**MEGA (mega.nz) akkauntingizda** saqlanadi. Har qanday S3 klienti (AWS SDK, boto3,
MinIO `mc`, rclone) unga oddiy S3 kabi ulanadi.

## Qanday ishlaydi

```
S3 klient ──HTTP──► megas3 serve ──HTTPS──► MEGA
                       │                    ├─ akkaunt "main":   Cloud Drive/MegaS3/blob-….bin
                       │                    ├─ akkaunt "extra1": Cloud Drive/MegaS3/blob-….bin
                       │                    └─ har birida: MegaS3/meta-….db (metadata zaxirasi)
                       └─ meta.db (SQLite): bucket/kalit → MEGA fayllari
```

- Har bir obyekt bo'laklarga (sukut bo'yicha 1 GB) bo'linadi. Har bir bo'lak **bo'sh joyi eng
  ko'p** akkauntning `MegaS3` papkasiga alohida fayl bo'lib yuklanadi. Akkaunt qo'shsangiz,
  ombor hajmi shuncha kattalashadi (bepul akkaunt 20 GB).
- **Har bir bo'lak 3 ta har xil akkauntda saqlanadi** (`MEGAS3_COPIES`, sukut bo'yicha 3).
  Nusxalarni MEGA o'zi yaratadi: bo'lakka vaqtinchalik ochiq havola qilinadi, boshqa
  akkaunt uni import qiladi, keyin havola yopiladi. Trafik server orqali o'tmaydi, yuklab
  olish limiti ham sarflanmaydi. Nusxalar yuklashdan keyin fonda, bir daqiqa ichida yaratiladi.
  Bitta akkaunt bloklansa, fayllar qolgan nusxalardan o'qiladi va server yetishmayotgan
  nusxani boshqa akkauntda qayta yaratadi. Har bir nusxa joy egallaydi: 3 ta nusxada
  foydali hajm jami hajmning uchdan biriga teng.
- Yuklash va o'qish oqim bilan: hech narsa serverda to'liq saqlanmaydi. MEGA faylni 1 MB'lik
  shifrlangan qismlarga bo'ladi. MegaS3 ularni parallel yuboradi va GET so'rovida faqat kerakli
  qismlarni oladi. Shuning uchun video istalgan joyidan ochiladi (HTTP Range).
- MEGA fayllarni o'zi shifrlaydi (kalit faqat sizning sessiyangizda).
- Metadata bazasi (`meta.db`) o'zgarsa, har 10 daqiqada **har bir akkauntga** zaxiralanadi
  (oxirgi 3 tasi qoladi). Server yo'qolsa, `megas3 restore` uni istalgan akkauntdan tiklaydi.

## O'rnatish

Go 1.26+ kerak:

```bash
git clone https://github.com/UzStack/teles3 && cd teles3
go build -o megas3 ./cmd/megas3
sudo install megas3 /usr/local/bin/
```

Keyin uchta buyruq:

```bash
megas3 init                       # sozlamalar va S3 kalitlari avtomatik yaratiladi
megas3 account add main           # MEGA email va parol so'raladi
megas3 serve                      # server ishga tushadi
megas3 connect                    # mc / aws / boto3 uchun tayyor buyruqlar
```

`init` parametrlari: `-listen 0.0.0.0:9000` (hamma uchun ochish), `-public-url https://s3.example.uz`,
`-data-dir /var/lib/megas3`. Sozlamalar `~/.config/megas3/megas3.env` ga yoziladi, server
o'rnatilganda esa `/etc/megas3/megas3.env` dan o'qiladi. Barcha sozlamalar
`deploy/megas3.env.example` da izohlari bilan berilgan.

### Server sifatida (systemd)

```bash
sudo useradd --system --home-dir /var/lib/megas3 --shell /usr/sbin/nologin megas3
sudo install -d -o megas3 -m 700 /var/lib/megas3
sudo install -d -m 750 -g megas3 /etc/megas3
sudo MEGAS3_CONFIG=/etc/megas3/megas3.env megas3 init -data-dir /var/lib/megas3
sudo chgrp megas3 /etc/megas3/megas3.env && sudo chmod 640 /etc/megas3/megas3.env
sudo install -m 755 deploy/megas3-admin.sh /usr/local/sbin/megas3   # root'dagi megas3 → megas3 foydalanuvchisi
sudo megas3 account add main
sudo install -m 644 deploy/megas3.service /etc/systemd/system/
sudo systemctl enable --now megas3
```

`/usr/local/sbin/megas3` root yozgan har bir `megas3 ...` buyrug'ini `megas3` foydalanuvchisi
nomidan bajaradi, shuning uchun sessiya va baza fayllarining egasi buzilmaydi.

## Akkauntlar

```bash
megas3 account                    # ro'yxat: email, MegaS3 ma'lumoti, band/jami joy, bo'sh joy
megas3 account add extra1         # yana bir akkaunt: ombor kattalashadi
megas3 account login extra1       # sessiya tugagan bo'lsa qayta kirish
megas3 account rm extra1          # faqat bo'sh akkaunt olib tashlanadi
```

- **Parol saqlanmaydi.** Kirishda faqat MEGA sessiyasi (`DATA_DIR/accounts/<nom>.json`,
  0600) saqlanadi. Ikki bosqichli kod yoqilgan bo'lsa, u ham so'raladi.
- Akkaunt qo'shgandan yoki olib tashlagandan keyin serverni qayta ishga tushiring.
- Sessiyani mega.nz → Sozlamalar → Xavfsizlik → Sessiyalar bo'limida yopsangiz, o'sha
  akkauntdagi fayllar o'qilmay qoladi. Shunda `megas3 account login <nom>` bilan qayta kiring.
- Ma'lumoti bor akkauntni olib tashlab bo'lmaydi, chunki undagi fayllar yo'qoladi.

## Boshqaruv

```bash
megas3 status                     # server, akkauntlar (bo'sh joy), bucketlar, zaxira vaqti
megas3 public add media/videos/   # papkani ochiq qilish (havolasiz o'qiladi)
megas3 presign -expires 2h videos/kino.mp4
megas3 restore -force             # metadata'ni MEGA'dagi eng yangi zaxiradan tiklash
```

## Ochiq (public) fayllar

Bucket, papka yoki faylni ochiq qilsangiz, u **havolasiz, muddatsiz** o'qiladi:
`https://s3.example.uz/media/videos/kino.mp4`. Faqat o'qish ochiladi: yozish, o'chirish va
boshqa bucketlar yopiqligicha qoladi. Restart kerak emas.

Kompyuterdan `mc` bilan:

```bash
mc anonymous set download megas3/media/videos/   # papka (oxiridagi / muhim)
mc anonymous set download megas3/media/kino.mp4  # bitta fayl
mc anonymous set download megas3/media           # butun bucket
mc anonymous set none megas3/media/videos/       # yopish
mc anonymous list megas3/media                   # nimalar ochiq
mc anonymous links --recursive megas3/media      # ochiq fayllar havolalari
```

Yoki serverda xuddi shu narsani `megas3` bilan (ikkalasi bitta qoidani o'zgartiradi):

```bash
megas3 public add media/videos/
megas3 public rm media/videos/
megas3 public                     # ro'yxat
```

`mc anonymous set upload|public` rad etiladi: anonim yozish har kimga akkauntingizni to'ldirish
imkonini berardi. Ochiq fayllarning barcha trafigi MEGA akkauntlaringiz orqali o'tadi va
MEGA'ning yuklab olish limitiga kiradi. Faqat tarqatishga huquqingiz bor fayllarni oching.

## Ulanish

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

MinIO klienti: `mc alias set megas3 http://127.0.0.1:9000 ACCESS SECRET`.

### Video havolasi

```bash
megas3 presign -expires 2h videos/kino/film.mp4
```

Havola ochilmaguncha MEGA'dan hech narsa olinmaydi. Pleyer havolani ochganda, faqat
so'ralgan qism MEGA'dan olinadi va oqim bilan uzatiladi.


### Yuklash havolasi (PUT yoki POST)

Kalitsiz odam yoki brauzer fayl yuklashi uchun:

```bash
megas3 presign -method PUT -expires 24h media/kino.mp4     # PUT havola: curl -T kino.mp4 "<havola>"
mc share upload --expire 24h megas3/media/kino.mp4         # POST forma: mc tayyor curl buyrug'ini beradi
```

POST (brauzer formasi) uchun SDK'lar `generate_presigned_post` / `createPresignedPost` beradi:
SigV4 va boto3'ning sukutdagi SigV2 imzosi, `content-length-range`, `starts-with`, `${filename}`,
`success_action_status`/`success_action_redirect` qo'llanadi. Formadagi fayl hajmi oldindan
noma'lum bo'lgani uchun 16 MB'lik bo'laklar bilan (xotirada bittadan) MEGA'ga yuboriladi.
Brauzerdan yuklash uchun `MEGAS3_CORS_ORIGINS` ga sayt manzilini yozing.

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
- **MEGA'ning yuklab olish limiti bor.** Bepul akkauntlarda bitta IP'dan bir necha soat ichida
  yuklab olinadigan hajm cheklangan (bir necha GB). Limit tugasa, o'qish MEGA tiklagunicha
  xato beradi. Ko'p o'qiladigan ombor uchun Pro akkaunt kerak bo'ladi. Yuklash (upload)
  bunday cheklanmagan.
- Ombor hajmi = akkauntlardagi bo'sh joy yig'indisi. Har bir akkauntda 64 MB zaxira qoldiriladi.
- MEGA'dagi `MegaS3` papkasidagi fayllarni qo'lda o'chirmang yoki ko'chirmang.
- Server sukut bo'yicha faqat `127.0.0.1` da tinglaydi. Internetga chiqarsangiz, HTTPS
  (`MEGAS3_TLS_*` yoki nginx/Caddy) va kuchli secret key ishlating.
- MEGA'dan foydalanish ularning shartlariga bo'ysunadi: faqat tarqatishga huquqingiz bor
  fayllarni saqlang va oching.

## Sinov rejimi (MEGA'siz)

```bash
MEGAS3_BACKEND=disk MEGAS3_ACCESS_KEY=test MEGAS3_SECRET_KEY=testsecret123456 megas3 serve
```

## Testlar

```bash
go test ./...
```
