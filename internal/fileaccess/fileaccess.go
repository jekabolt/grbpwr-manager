// Package fileaccess — ПУБЛИЧНАЯ ССЫЛКА НА ФАЙЛ БИБЛИОТЕКИ: минт токена скоупа 'f' для
// админских ответов и обслуживание GET|HEAD /api/f/{token} без JWT.
//
// Посадка списана с публичного наряда на партию (internal/runpackaccess) и с токенизированного
// чтения выкроек (internal/patternaccess), и списана намеренно: свойства, ради которых там всё
// сделано именно так, здесь те же. Токен аутентифицирует САМ СЕБЯ — админской авторизации в
// этом пути нет, потому что ссылку открывает подрядчик, у которого нет аккаунта. Любой отказ
// (битая подпись, чужой скоуп, устаревшее поколение, отзыв, срок, СМЕНА УРОВНЯ, лимит) — один
// и тот же ГОЛЫЙ 404: снаружи «такого файла нет» и «файл закрыли» обязаны быть неразличимы,
// иначе перебор токенов превращается в способ узнать, что файл существует. Причина уходит
// только в аудит и уходит с сэмплированием.
//
// ЧЕГО ЗДЕСЬ НЕТ И НЕ ПОЯВИТСЯ.
//
//  1. ACL БАКЕТА. Объект остаётся приватным навсегда; публичность даёт ЭТОТ маршрут, который
//     на каждое попадание минтит короткоживущий presigned url. Публичный ACL нельзя отозвать
//     сменой уровня — он переживёт и уровень, и сам файл, и любую нашу логику.
//  2. ЧУЖИХ КЛЮЧЕЙ. object_key берётся ТОЛЬКО из строки library_file (entity.LibraryFileLinkTarget),
//     никогда из запроса. Это и есть то, что не даёт подписывателю стать оракулом на
//     произвольный объект бакета.
//  3. INLINE ДЛЯ svg И html. Presigned url смотрит в origin бакета, поэтому отрисованный на
//     месте svg или html исполнил бы скрипты в контексте этого origin. Аллоулист безопасных
//     типов один на всю библиотеку — dto.IsInlineSafeContentType.
package fileaccess

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jekabolt/grbpwr-manager/internal/pdfpreview"

	"github.com/go-chi/chi/v5"
	"github.com/jekabolt/grbpwr-manager/internal/bucket"
	"github.com/jekabolt/grbpwr-manager/internal/dto"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	"github.com/jekabolt/grbpwr-manager/internal/middleware"
	"github.com/jekabolt/grbpwr-manager/internal/patterntoken"
	"github.com/jekabolt/grbpwr-manager/internal/ratelimit"
)

// Files — узкий срез dependency.Files, который нужен публичному маршруту. dependency.Files его
// удовлетворяет; узкий он затем, чтобы тест этого пакета собирался на фейке в двадцать строк, а
// не на моке всей библиотеки — и чтобы из этого пакета физически нельзя было прочитать ни тему,
// ни владельца, ни обсуждение.
type Files interface {
	GetFileByPublicLink(ctx context.Context, fileID int) (*entity.LibraryFileLinkTarget, error)
	RecordPublicAccess(ctx context.Context, counts map[int]int64, last map[int]time.Time) error
}

// Presigner — узкий срез dependency.FileStore. ИМЕННО PresignLibraryObjectShortLived, а не пары
// «подписать что угодно»: у метода свой сегмент-гейт (files-library/), и он единственный
// легитимный способ подписать объект библиотеки для этого маршрута.
//
// И ИМЕННО КОРОТКОЖИВУЩИЙ, А НЕ ОКОННЫЙ PresignLibraryObject. Оконный подписывает на 6–12 часов и
// мемоизирует строку на процесс; выданный им url переживает и «пересоздать», и истёкший срок, и
// смену уровня — то есть ровно те три вещи, которыми этот маршрут закрывается. Отзыв, который
// действует через двенадцать часов, — это не отзыв. Панели мемоизация нужна (эмбеды), здесь она
// не нужна никому: ссылку открывают один раз.
type Presigner interface {
	PresignLibraryObjectShortLived(ctx context.Context, objectKey string, download bool, downloadName string) (string, time.Time, error)
}

// Reader — узкий срез dependency.FileStore: ВЫТАЩИТЬ ОДИН ПРИВАТНЫЙ ОБЪЕКТ В ПАМЯТЬ.
//
// Нужен ради одного: страница ссылки на .md обязана ПОКАЗАТЬ документ, а не предложить его
// скачать. Подписанным url это не решается — text/markdown не в inline-аллоулисте (и не будет:
// подпись смотрит в origin бакета), а fetch подписанного url из браузера упирается в CORS
// бакета, за эти грабли фича выкроек уже заплатила. Значит текст обязан приехать ТЕМ ЖЕ
// ответом, что и метаданные.
//
// ЧИТАЕТСЯ ТОТ ЖЕ КЛЮЧ, ЧТО И ПОДПИСЫВАЕТСЯ, и берётся он из строки файла (см. ObjectKey в
// entity.LibraryFileLinkTarget) — из запроса ключ не принимается никогда, иначе маршрут стал бы
// оракулом на произвольный объект бакета. Свой потолок у метода уже есть
// (bucket.maxLibraryReadBytes): публичный маршрут не имеет права тянуть в память сколько
// попросят.
type Reader interface {
	GetLibraryObject(ctx context.Context, objectKey string) ([]byte, error)
}

const (
	// Пер (ip|файл). Ссылку открывают, перезагружают и тянут второй раз ради скачивания —
	// бюджету достаточно покрывать это.
	perTokenWindow = time.Minute
	perTokenMax    = 60

	// СВОЙ бюджет на ip, отдельный от /api/p, /api/pv и /api/rp. Популяции разные: здесь за
	// ссылкой сидит человек ВНЕ компании, которому её прислали, а общий бюджет означал бы, что
	// подрядчик тратит анти-скан-запас, заведённый под другую угрозу. Отказ по лимиту — тот же
	// голый 404 с причиной в Debug, то есть в поле это звучало бы как «ссылка не работает», и
	// в логах нечем было бы возразить.
	perIPWindow = time.Minute
	perIPMax    = 600

	statsFlushInterval = time.Minute

	// deniedLogSample — 1 из N отказов пишется на Info, остальные на Debug (см. notFound).
	deniedLogSample = 10

	// maxPendingFiles — потолок числа РАЗЛИЧНЫХ файлов в неотправленной пачке статистики.
	// Счётчики уже накопленных файлов растут дальше, а вот число ключей растёт вместе с
	// длительностью аварии базы и ничем сверху не ограничено. Тот же размен, что в
	// runpackaccess: статистика теряется громко, процесс живёт.
	maxPendingFiles = 4096
)

// Service минтит публичные ссылки и обслуживает /api/f/{token}.
type Service struct {
	files   Files
	presign Presigner
	// reader может быть nil — тогда ответ ?mode=json просто не несёт поля `text`, как было до
	// этой правки. Сборки без бакета (тесты админского сервера) от этого не падают: показ
	// документа — свойство ответа, а не условие его существования, ровно как и миниатюра.
	reader Reader
	minter *patterntoken.Minter

	// baseURL — внешний origin этого бэкенда (PatternToken.PublicBaseURL без хвостового слэша).
	// Ссылка АБСОЛЮТНАЯ, потому что её копируют в мессенджер, а не открывают из панели.
	baseURL string

	tokenLimiter *ratelimit.Limiter
	ipLimiter    *ratelimit.Limiter

	// Отложенная статистика: маршрут публичный, и запись строки в базу на каждый заход — это
	// способ уронить базу чужими руками. Аудит — это строка slog на попадание, а счётчики
	// сворачиваются пачкой раз в минуту.
	// Пачки ключуются командой, под которой записано обращение (teams.go): сброс пишет каждую
	// пачку со своей командой в ctx, а не прибивает всё к команде №1.
	statsMu sync.Mutex
	stats   teamStats
	// folderStats — the same debounced counters for folder links (folder.go), flushed into
	// library_folder_public_access.
	folderStats teamStats

	// folders / media serve /api/fd/{token} (folder.go); nil until SetFolders.
	folders Folders
	media   bucket.ManagedObjectGetter
	// zipper streams a folder link's «download all» (?zip=1); nil until SetFolderZip.
	zipper FolderZipWriter
	stopCh chan struct{}
	// flushDone закрывается тикером при выходе; Stop ЖДЁТ его прежде чем досбросить остаток,
	// иначе сброс по тику продолжал бы писать в базу, которую App.Stop закрывает следом.
	flushDone chan struct{}
	stopOnce  sync.Once

	// deniedSeq крутит 1-из-N сэмплирование строк отказа.
	deniedSeq atomic.Int64
}

// New собирает сервис. Пустой pepper — отказ на старте (patterntoken.NewMinter): пустой ключ
// HMAC сделал бы подделываемой каждую ссылку каждым, кто прочитал этот файл.
func New(files Files, presign Presigner, reader Reader, pepper, baseURL string) (*Service, error) {
	minter, err := patterntoken.NewMinter(pepper)
	if err != nil {
		return nil, err
	}
	s := &Service{
		files:        files,
		presign:      presign,
		reader:       reader,
		minter:       minter,
		baseURL:      strings.TrimRight(baseURL, "/"),
		tokenLimiter: ratelimit.NewLimiter(perTokenWindow, perTokenMax),
		ipLimiter:    ratelimit.NewLimiter(perIPWindow, perIPMax),
		stats:        teamStats{},
		folderStats:  teamStats{},
		stopCh:       make(chan struct{}),
		flushDone:    make(chan struct{}),
	}
	go s.flushLoop()
	return s, nil
}

// LinkURL отдаёт публичный адрес файла для поколения epoch. Безопасен на nil-получателе
// (тесты и часть сборок админского сервера живут без сервиса) — тогда блок доступа приезжает
// без url, а не падает: ссылка это свойство ответа, а не условие его существования.
//
// ДЕТЕРМИНИРОВАН: одно поколение одного файла всегда даёт одну строку. Именно поэтому
// «пересоздать» — это +1 к поколению, а не выпуск второй ссылки рядом.
func (s *Service) LinkURL(fileID, epoch int) string {
	if s == nil || fileID <= 0 {
		return ""
	}
	return s.LinkURLFor(patterntoken.TeamOne, fileID, epoch)
}

// LinkURLFor is LinkURL of a file of team `team`: team #1 keeps its v1 url, any other team gets a
// v2 token that carries (and signs) the team.
func (s *Service) LinkURLFor(team int64, fileID, epoch int) string {
	if s == nil || fileID <= 0 {
		return ""
	}
	return s.baseURL + "/api/f/" + s.minter.MintFor(team, patterntoken.ScopeFile, int64(fileID), epoch)
}

// Handler адаптирует ServeFile под монтирование в http-сервере.
func (s *Service) Handler() http.Handler { return http.HandlerFunc(s.ServeFile) }

// Stop останавливает сброс статистики (идемпотентно) и досбрасывает накопленное — дождавшись
// тикера, чтобы последний сброс не пересёкся с закрытием базы.
func (s *Service) Stop() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
		<-s.flushDone
		s.flushStats()
		s.tokenLimiter.Stop()
		s.ipLimiter.Stop()
	})
}

func (s *Service) flushLoop() {
	t := time.NewTicker(statsFlushInterval)
	defer t.Stop()
	defer close(s.flushDone)
	for {
		select {
		case <-t.C:
			s.flushStats()
		case <-s.stopCh:
			return
		}
	}
}

// flushStats сбрасывает накопленное в базу и ВОЗВРАЩАЕТ пачку в pending при неудаче: счётчик и
// время последнего обращения — единственный ответ на вопрос «этой ссылкой вообще пользуются»,
// и молча потерянная минута читается как «не пользуются».
func (s *Service) flushStats() {
	s.statsMu.Lock()
	batches := s.stats
	s.stats = teamStats{}
	folderBatches := s.folderStats
	s.folderStats = teamStats{}
	s.statsMu.Unlock()
	for _, b := range batches {
		s.flushBatch(b)
	}
	for _, b := range folderBatches {
		s.flushFolderBatch(b)
	}
}

// flushBatch пишет пачку одной команды с этой командой в ctx (без команды — как раньше, голый ctx).
func (s *Service) flushBatch(b *statsBatch) {
	ctx, cancel := context.WithTimeout(b.ctx(context.Background()), 10*time.Second)
	defer cancel()
	if err := s.files.RecordPublicAccess(ctx, b.count, b.last); err != nil {
		slog.Default().ErrorContext(ctx, "library file public access stats flush failed",
			slog.String("err", err.Error()))
		s.returnUnflushed(b)
	}
}

// returnUnflushed СКЛАДЫВАЕТ несохранённую пачку с тем, что накопилось за время записи, а не
// присваивает: пока шла запись, noteAccess уже клал новые попадания в свежие карты, и
// присвоение затёрло бы их ровно так же, как их затирала бы потерянная пачка. Время последнего
// обращения берётся МАКСИМУМОМ по той же причине.
// Потолок maxPendingFiles — на процесс, суммарно по всем командам.
func (s *Service) returnUnflushed(b *statsBatch) {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	if dropped := s.stats.merge(b, maxPendingFiles); dropped > 0 {
		slog.Default().Error("library file public access stats pending overflow, counters dropped",
			slog.Int("dropped_files", dropped), slog.Int("pending_files", s.stats.size()))
	}
}

func (s *Service) noteAccess(ctx context.Context, fileID int) {
	s.statsMu.Lock()
	s.stats.note(ctx, fileID, time.Now().UTC())
	s.statsMu.Unlock()
}

// ServeFile обслуживает GET|HEAD /api/f/{token}: 302 на короткоживущий presigned url, либо
// метаданные при ?mode=json. Каждый отрицательный исход — один и тот же голый 404.
func (s *Service) ServeFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token := chi.URLParam(r, "token")
	ip := middleware.ClientIPFromRequest(r)

	notFound := func(reason string) {
		// ПРИЧИНА живёт в аудите и никогда в ответе. Отказы сэмплируются на Info (каждый
		// deniedLogSample-й), остальные на Debug: эндпоинт неаутентифицированный, и строка
		// лога на каждый отбитый запрос — усилитель объёма логов, который может дёрнуть кто
		// угодно из интернета.
		level := slog.LevelDebug
		if s.deniedSeq.Add(1)%deniedLogSample == 0 {
			level = slog.LevelInfo
		}
		slog.Default().Log(ctx, level, "library file link denied",
			slog.String("reason", reason), slog.String("ip", ip),
			slog.String("ua", r.UserAgent()))
		http.NotFound(w, r)
	}

	if !s.ipLimiter.Allow(ip) {
		notFound("ip rate limited")
		return
	}
	team, scope, id, epoch, err := s.minter.ParseTeam(token)
	if err != nil {
		notFound("bad token")
		return
	}
	// The second lock behind the edge, which binds this request to the token's own signed team
	// (tenantbind): a token of any other team never reaches a row of the team this request runs as.
	if team != patterntoken.LinkTeam(ctx) {
		notFound("team mismatch")
		return
	}
	teamKey := "t" + strconv.FormatInt(team, 10) + "|"
	// СКОУП-ALLOWLIST. Здесь id — это id ФАЙЛА, а токены 'i'/'p' несут id строки
	// pattern_object_access, 'c' — id тех-карты, 'r' — id прогона. Все четыре пространства
	// пересекаются числами, поэтому принятый чужой скоуп означал бы выдачу файла, у которого
	// просто совпал номер с выкройкой, карточкой или партией. Allowlist, а не denylist:
	// будущий скоуп обязан упереться здесь, а не унаследовать семантику файла по умолчанию.
	if scope != patterntoken.ScopeFile {
		notFound("wrong token scope")
		return
	}
	// Ключ по РАСПАРСЕННОМУ id: Parse уже пришпилил каноническое написание, но бюджет — про
	// файл, а строковый ключ выдал бы новое ведро на каждый вариант написания токена.
	if !s.tokenLimiter.Allow(ip + "|" + teamKey + "f|" + strconv.Itoa(int(id))) {
		notFound("token rate limited")
		return
	}
	fileID := int(id)
	row, err := s.files.GetFileByPublicLink(ctx, fileID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Ни файла, ни строки доступа — снаружи это одно и то же «нет такого».
			notFound("no access row")
		} else {
			slog.Default().ErrorContext(ctx, "library file link lookup failed", slog.String("err", err.Error()))
			notFound("lookup error")
		}
		return
	}
	now := time.Now().UTC()
	switch {
	case row.AccessLevel != entity.LibraryFileAccessLink:
		// ГЛАВНАЯ ПРОВЕРКА ЭТОГО МАРШРУТА, и она на строке ФАЙЛА, а не на наличии строки
		// доступа: строка доступа переживает уровень, поэтому файл, переключённый обратно в
		// `team`, обязан быть мёртв по ссылке ПРИ ЛЮБОМ совпадении поколения.
		notFound("level is not link")
		return
	case row.Epoch != epoch:
		notFound("stale epoch")
		return
	case row.RevokedAt.Valid:
		// ВТОРОЙ РУБИЛЬНИК, НЕЗАВИСИМЫЙ ОТ УРОВНЯ. Панель ставит этот штамп при уходе с `link`
		// (там он дублирует проверку выше и служит читаемым состоянием), но проверка нужна не ради
		// панели: это единственный способ погасить ОДНУ ссылку прямо в базе, не трогая уровень
		// файла и не объясняя людям, почему файл вдруг закрылся. Снимает штамп только возврат на
		// уровень — «пересоздать» его переживает намеренно.
		notFound("revoked")
		return
	case row.ExpiresAt.Valid && now.After(row.ExpiresAt.Time):
		notFound("expired")
		return
	}

	s.serveFileTarget(w, r, row, ip, notFound, func(ctx context.Context) { s.noteAccess(ctx, fileID) })
}

// serveFileTarget is the part of ServeFile after every check passed: presign and answer (302, or
// metadata at ?mode=json). The folder link (folder.go) serves its files through the same code, so a
// file opened from a folder page behaves exactly like the file's own link.
func (s *Service) serveFileTarget(w http.ResponseWriter, r *http.Request, row *entity.LibraryFileLinkTarget,
	ip string, notFound func(string), note func(ctx context.Context)) {
	ctx := r.Context()
	fileID := row.FileId
	// INLINE ТОЛЬКО БЕЗОПАСНЫМ ТИПАМ. Всё остальное — включая svg и html — уходит вложением,
	// сколько бы раз ни просили обратное: presigned url смотрит в origin бакета, и
	// отрисованный на месте документ исполнил бы скрипты в его контексте. `?dl=1` может
	// сделать вложением безопасный тип, но не может сделать inline небезопасный.
	download := r.URL.Query().Get("dl") == "1" || !dto.IsInlineSafeContentType(row.ContentType)
	// Имя вложения — ТОЛЬКО из строки базы: оно приземляется в заголовок ответа, и параметр
	// запроса на его месте был бы инъекцией в Content-Disposition.
	//
	// Подпись КОРОТКОЖИВУЩАЯ и не мемоизированная (см. Presigner): за этой строкой стоит человек
	// вне компании, и единственное, чем его можно отключить, — истечение подписи. Всё остальное
	// (поколение, срок, уровень) проверяется ЗДЕСЬ и на уже выданный bucket-url не действует.
	signed, expiresAt, err := s.presign.PresignLibraryObjectShortLived(ctx, row.ObjectKey, download, row.FileName)
	if err != nil {
		slog.Default().ErrorContext(ctx, "library file presign failed", slog.String("err", err.Error()))
		notFound("presign error")
		return
	}

	slog.Default().InfoContext(ctx, "library file link access",
		slog.Int("file_id", fileID), slog.String("ip", ip),
		slog.String("ua", r.UserAgent()), slog.Bool("dl", download))
	note(ctx)

	// Адрес токена стабилен, а то, что за ним, — нет: файл отзывают, переключают уровень и
	// пересоздают ссылку. Общим кэшам его хранить нельзя.
	w.Header().Set("Cache-Control", "private, no-store")
	if !download && r.URL.Query().Get("mode") == "pdf" {
		reader, ok := s.reader.(interface {
			OpenLibraryObject(context.Context, string) (io.ReadCloser, int64, error)
		})
		if !ok || !strings.EqualFold(strings.TrimSpace(strings.SplitN(row.ContentType, ";", 2)[0]), "application/pdf") {
			notFound("no pdf")
			return
		}
		stream, size, err := reader.OpenLibraryObject(ctx, row.ObjectKey)
		if err != nil || !pdfpreview.Write(w, stream, size) {
			notFound("no pdf")
		}
		return
	}
	if r.URL.Query().Get("mode") == "json" {
		// Для страницы приземления: она рисует имя, тип и размер и только потом ведёт к
		// байтам — а ещё это единственный способ отдать presigned url тому, кто тянет файл
		// через fetch (кросс-доменный редирект обнуляет origin и ломает CORS бакета).
		body := map[string]any{
			"url":          signed,
			"expires_at":   expiresAt.Format(time.RFC3339),
			"file_name":    row.FileName,
			"content_type": row.ContentType,
			"size_bytes":   row.SizeBytes,
			"download":     download,
		}
		// МИНИАТЮРА — ЧТОБЫ ССЫЛКА ПОКАЗЫВАЛА ДОКУМЕНТ, А НЕ ЕГО ИМЯ. Договор, эскиз, чертёж
		// приезжают подрядчику строкой «birka_sostav_RU_v2.pdf» и двумя кнопками: чтобы понять,
		// тот ли это файл, его приходится скачать. У библиотеки для таких файлов уже есть
		// отрисованная первая страница — этот ключ и подписывается здесь.
		//
		// ВСЕГДА INLINE, СКОЛЬКО БЫ НИ ПРОСИЛИ `?dl=1`: миниатюра — это картинка, которую
		// рисует <img>, и вложением она бы просто не показалась. `dl` относится к САМОМУ
		// файлу и на неё не переносится.
		//
		// ОТКАЗ ПОДПИСИ МИНИАТЮРЫ НЕ УБИВАЕТ ОТВЕТ. Ключ мог остаться от удалённого объекта или
		// не пройти сегментный гейт; и то и другое — повод не показать картинку, а не повод
		// сказать «ссылка не работает» про живой файл. Тогда поля просто нет, и страница рисует
		// то же, что рисовала раньше.
		if key := strings.TrimSpace(row.PreviewObjectKey.String); key != "" {
			previewURL, _, perr := s.presign.PresignLibraryObjectShortLived(ctx, key, false, row.FileName)
			if perr != nil {
				slog.Default().WarnContext(ctx, "library file preview presign failed",
					slog.Int("file_id", fileID), slog.String("err", perr.Error()))
			} else {
				body["preview_url"] = previewURL
			}
		}
		// ТЕКСТ ДОКУМЕНТА ЦЕЛИКОМ — ДЛЯ ТЕХ ТИПОВ, У КОТОРЫХ ПОКАЗАТЬ ЗНАЧИТ ПРОЧИТАТЬ.
		//
		// Претензия владельца дословно: «если мы шейрим маркдаун документ, там должна быть
		// ссылка, где сразу можно посмотреть весь документ, а не только скачать». У .md нет ни
		// inline-подписи (тип не в аллоулисте), ни отрисованной первой страницы — то есть до
		// этой правки заметка, отправленная подрядчику, приезжала именем файла и кнопкой
		// «скачать», и прочитать её в браузере было нечем.
		//
		// ПРИЗНАК ТОТ ЖЕ, ЧТО У ЭКРАНА ЗАМЕТКИ (dto.IsLibraryNoteFile): тип И расширение. Второй
		// список «что считать текстом» разошёлся бы с первым, и файл, который админка открывает
		// заметкой, публичная страница показывала бы двоичным.
		//
		// ЧТЕНИЕ НЕ УБИВАЕТ ОТВЕТ. Объект больше потолка чтения, пропал из бакета, оказался не
		// UTF-8 — это повод не показать текст, а не сказать «ссылка не работает» про живой файл:
		// поля просто нет, и страница рисует то же, что рисовала раньше (имя, тип, размер,
		// «скачать»).
		// РАЗМЕР СМОТРИМ ДО ЧТЕНИЯ, А НЕ ПОСЛЕ. Маршрут публичный и неаутентифицированный: до этой
		// правки одно попадание стоило процессу подписи и нисколько байт, теперь — чтения объекта
		// в память. Строка файла знает размер заранее, и объект крупнее потолка заметки читать
		// незачем: `ValidateLibraryNoteContent` всё равно откажет, только уже с полумегабайтом в
		// памяти на каждый запрос из бюджета лимитера.
		if s.reader != nil && row.SizeBytes <= entity.MaxLibraryNoteBytes &&
			dto.IsLibraryNoteFile(row.ContentType, row.FileName) {
			if raw, rerr := s.reader.GetLibraryObject(ctx, row.ObjectKey); rerr != nil {
				slog.Default().WarnContext(ctx, "library file text read failed",
					slog.Int("file_id", fileID), slog.String("err", rerr.Error()))
			} else if text := string(raw); dto.ValidateLibraryNoteContent(text) == nil {
				// Тот же потолок и та же проверка UTF-8, что у редактора: текст, который админка
				// отказывается открыть заметкой, публичная страница показывать не берётся тоже.
				body["text"] = text
			} else {
				slog.Default().WarnContext(ctx, "library file text is not shown as a document",
					slog.Int("file_id", fileID), slog.Int("bytes", len(raw)))
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
		return
	}
	http.Redirect(w, r, signed, http.StatusFound)
}
