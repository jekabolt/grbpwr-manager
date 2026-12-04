package bucket

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/minio/minio-go/v7"
)

// Ф8 — ЧТЕНИЕ ПРИВАТНОГО ОБЪЕКТА БИБЛИОТЕКИ.
//
// До сих пор в bucket не было НИ ОДНОГО чтения объекта: только Upload*/Presign*/Delete*. Чтение
// появляется ради одного случая — текст заметки едет клиенту по RPC, а не подписанной ссылкой
// (text/markdown не в inline-allowlist, а fetch подписанного URL из JS упирается в CORS бакета —
// грабли выкроек).
//
// Гарды, без которых метод превращается в оракул по бакету:
//   - ключ обязан лежать под files-library/ (isManagedKeyInSegment, тот же гард, что у
//     PresignLibraryObject) — чужой префикс это ОТКАЗ;
//   - читается не больше потолка заметки с запасом — превышение это тоже отказ, а не усечение:
//     половина текста хуже отсутствия текста;
//   - ключ приходит ТОЛЬКО из строки БД. Это свойство вызывающего, а не метода, поэтому его
//     обязаны держать оба легитимных пути (хендлер заметки и публичный маршрут /api/f/{token}).

const (
	// libraryReadHeadroom is the slack above the note cap. Потолок заметки считается по тексту,
	// который прислал редактор, а с диска приезжает объект — тот же текст, но, например, с BOM или
	// с хвостом перевода строки. Запас в 64 KiB отделяет «человек написал больше, чем можно» от
	// «объект на байт длиннее, чем ожидал вызывающий», и второе не должно выглядеть как первое.
	libraryReadHeadroom = 64 * 1024
	// maxLibraryReadBytes — сколько метод согласен вытащить в память ЗА ОДИН вызов. Это не свойство
	// заметки, а свойство чтения: библиотека принимает файлы в десятки мегабайт, и метод, читающий
	// «что дадут», превратил бы карточку любого такого файла в способ выесть память процесса.
	maxLibraryReadBytes = entity.MaxLibraryNoteBytes + libraryReadHeadroom
)

var (
	// ErrLibraryObjectKeyNotManaged — ключ не из библиотеки. Отдельная ошибка, а не просто текст:
	// вызывающему по ней видно, что запрос был отклонён ГАРДОМ, а не бакетом, и это единственный
	// случай, когда ответ не зависит от того, что лежит в хранилище.
	ErrLibraryObjectKeyNotManaged = errors.New("bucket: object key is not a managed files-library key")
	// ErrLibraryObjectTooLarge — объект длиннее потолка чтения. Отказ, а не обрезка.
	ErrLibraryObjectTooLarge = errors.New("bucket: library object is larger than the read limit")
)

// GetLibraryObject reads a PRIVATE library object into memory.
//
// РАНЬШЕ ЗДЕСЬ СТОЯЛ RANGE-ЗАПРОС НА ПОТОЛОК, И ОН ЛОМАЛ ПУСТОЙ ОБЪЕКТ. Диапазон `bytes=0-N`
// на объекте нулевой длины по стандарту неудовлетворим, и S3 отвечает 416, а не пустым телом.
// Заметка же создаётся ИМЕННО ПУСТОЙ: имя спрашивают сразу, текст набирают потом — то есть
// каждая только что созданная заметка не читалась вовсе, и «текст не прочитался» встречало
// человека на первом же экране.
//
// Потолок никуда не делся, он просто там, где ему и место: `readWithinLimit` берёт из потока
// не больше `maxLibraryReadBytes+1` байт и отказывает, если пришло больше. Лишний байт нужен
// ровно затем, чтобы отличить «ровно потолок» от «больше потолка». Скачать объект целиком это
// по-прежнему не даёт: чтение обрывается на потолке, а соединение закрывается по `defer`.
func (b *Bucket) GetLibraryObject(ctx context.Context, objectKey string) ([]byte, error) {
	return b.GetLibraryObjectWithin(ctx, objectKey, maxLibraryReadBytes)
}

// GetLibraryObjectWithin is GetLibraryObject with the caller's own ceiling. Просмотр вложения в
// задаче читает файлы крупнее заметки, но гарды те же: ключ только под files-library/, и превышение
// потолка это отказ, а не обрезка.
func (b *Bucket) GetLibraryObjectWithin(ctx context.Context, objectKey string, limit int64) ([]byte, error) {
	key := strings.Trim(objectKey, "/")
	// Гард ПЕРВЫМ и до всякого обращения к клиенту: метод не должен уметь сходить в бакет за
	// произвольным ключом, даже чтобы получить оттуда отказ.
	if !isManagedKeyInSegment(key, libraryFolder) {
		return nil, fmt.Errorf("%w: %q", ErrLibraryObjectKeyNotManaged, objectKey)
	}

	cli, bucketName, err := b.libraryReadSource(ctx, key)
	if err != nil {
		return nil, err
	}
	obj, err := cli.GetObject(ctx, bucketName, key, minio.GetObjectOptions{})
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't open library object",
			slog.String("key", key), slog.String("err", err.Error()))
		return nil, fmt.Errorf("get library object %q: %w", key, err)
	}
	defer obj.Close()

	// minio отдаёт объект лениво: отсутствующий ключ и любой отказ бакета приезжают ПЕРВЫМ Read,
	// а не из GetObject — поэтому единственное место, где их видно, здесь.
	data, err := readWithinLimit(obj, limit)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't read library object",
			slog.String("key", key), slog.String("bucket", bucketName), slog.String("err", err.Error()))
		return nil, fmt.Errorf("read library object %q: %w", key, err)
	}
	return data, nil
}

// OpenLibraryObject opens a PRIVATE library object for streaming. It has the same segment and
// legacy-source gates as GetLibraryObject, but no in-memory size ceiling: callers must stream and
// close the returned body. Stat happens before return so a missing object can be skipped before a
// ZIP entry header is written.
func (b *Bucket) OpenLibraryObject(ctx context.Context, objectKey string) (io.ReadCloser, int64, error) {
	key := strings.Trim(objectKey, "/")
	if !isManagedKeyInSegment(key, libraryFolder) {
		return nil, 0, fmt.Errorf("%w: %q", ErrLibraryObjectKeyNotManaged, objectKey)
	}
	cli, bucketName, err := b.libraryReadSource(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	obj, err := cli.GetObject(ctx, bucketName, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, 0, fmt.Errorf("get library object %q: %w", key, err)
	}
	info, err := obj.Stat()
	if err != nil {
		_ = obj.Close()
		return nil, 0, fmt.Errorf("stat library object %q: %w", key, err)
	}
	return obj, info.Size, nil
}

// readWithinLimit reads at most limit bytes and REFUSES when there is more.
//
// Отдельная функция, потому что это единственная часть чтения, которую можно доказать без бакета:
// граница «ровно потолок / потолок плюс байт» проверяется прямо на ней.
func readWithinLimit(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: over %d bytes", ErrLibraryObjectTooLarge, limit)
	}
	return data, nil
}
