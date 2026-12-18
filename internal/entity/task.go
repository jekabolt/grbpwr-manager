package entity

import (
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// Отказы, у которых есть ФРАЗА, а не код нарушения ключа. Оба про отношения между двумя живыми
// карточками, поэтому живут здесь, а не рядом с ErrTaskNeedsProjectTopic (та — про семью «проектное
// свойство бывает только у проекта»).
//
// Хендлер обязан проверять их ПОСЛЕ sql.ErrNoRows: «задачи нет» и «так связывать нельзя» — разные
// ответы на разные ошибки человека, и порядок здесь несущий (тот же порядок, что в UpdateTask).
var (
	// ErrTaskParentCycle — предлагаемый родитель является потомком самой задачи (или ею самой).
	// Ловится подъёмом по цепочке parent_task_id ВНУТРИ пишущей SERIALIZABLE-транзакции: только там
	// чтение цепочки запирает строки и закрывает гонку двух встречных SetTaskParent.
	ErrTaskParentCycle = errors.New("a task cannot become a subtask of its own descendant")
	// ErrTaskReverseBlock — обратная связь blocks уже существует (B блокирует A, просят A блокирует
	// B). Это ошибка ВСЕГДА и проверяется одним SELECT. Длинные циклы (A→B→C→A) наоборот терпятся:
	// блокер здесь совет, а не замок, и отказ «эта связь замыкает цикл через 4 задачи» ценой обхода
	// графа на каждую вставку путал бы сильнее самого цикла.
	ErrTaskReverseBlock = errors.New("these tasks already block each other the other way round")
)

// Board refusals. The handler maps them to gRPC codes; the store returns them from inside the
// writing transaction, where the board row is read under SERIALIZABLE locks.
var (
	// ErrTaskBoardNotFound — the referenced board (by id or by legacy slug) does not exist.
	ErrTaskBoardNotFound = errors.New("task board not found")
	// ErrTaskBoardLast — deleting it would leave no board at all.
	ErrTaskBoardLast = errors.New("the last task board cannot be deleted")
	// ErrTaskBoardNotEmpty — the board still has tasks (archived included) and no move target was given.
	ErrTaskBoardNotEmpty = errors.New("task board is not empty: choose a board to move its tasks to")
	// ErrTaskBoardMoveTarget — the move target is the board being deleted or does not exist.
	ErrTaskBoardMoveTarget = errors.New("invalid board to move tasks to")
	// ErrTaskBoardSetMismatch — a reorder did not name every current board exactly once.
	ErrTaskBoardSetMismatch = errors.New("board ids must contain every existing board exactly once")
	// ErrTaskBoardTickerTaken — the ticker asked for a new board is already another board's.
	ErrTaskBoardTickerTaken = errors.New("another board already uses this ticker")
	// ErrTaskBoardTickerInvalid — a board ticker must be a letter then up to 7 letters/digits.
	ErrTaskBoardTickerInvalid = errors.New("ticker must be 1-8 latin letters or digits, starting with a letter")
)

// TaskBoard is the LEGACY department-lane enum string (task.board). Since migration 0420 boards are
// rows of task_board and placement is Task.BoardId; the six former enum values survive as the
// seeded boards' slugs, so an old client's enum still resolves. task.board is written as the slug
// for a seeded board and as TaskBoardLegacyValue(id) for a custom one, until the column is dropped.
type TaskBoard string

const (
	TaskBoardDevelopment TaskBoard = "development"
	TaskBoardDesign      TaskBoard = "design"
	TaskBoardMarketing   TaskBoard = "marketing"
	TaskBoardProduction  TaskBoard = "production"
	TaskBoardSourcing    TaskBoard = "sourcing"
	TaskBoardContent     TaskBoard = "content"
)

// ValidTaskBoards is the set of seeded-board slugs (the former enum).
var ValidTaskBoards = map[TaskBoard]bool{
	TaskBoardDevelopment: true,
	TaskBoardDesign:      true,
	TaskBoardMarketing:   true,
	TaskBoardProduction:  true,
	TaskBoardSourcing:    true,
	TaskBoardContent:     true,
}

// TaskBoardNameMaxLen bounds a board name (task_board.name VARCHAR(64)).
const TaskBoardNameMaxLen = 64

// TaskBoardRef names a board on the way IN: Id wins; otherwise Slug (an old client's enum); both
// zero = "none" (MoveTask: keep the current board).
type TaskBoardRef struct {
	Id   int
	Slug TaskBoard
}

// IsZero reports that neither an id nor a slug was given.
func (r TaskBoardRef) IsZero() bool { return r.Id <= 0 && r.Slug == "" }

// TaskBoardEntry is one board row with its task counts, as the board rail draws it.
type TaskBoardEntry struct {
	Id   int    `db:"id"`
	Name string `db:"name"`
	// Slug is the former enum string for the six seeded boards; invalid/NULL = a custom board.
	Slug sql.NullString `db:"slug"`
	// Ticker is the task key prefix (LEK in LEK-67), 0502. NULL only until the store derives it.
	Ticker    sql.NullString `db:"ticker"`
	Position  int            `db:"position"`
	CreatedBy string         `db:"created_by"`
	CreatedAt time.Time      `db:"created_at"`
	UpdatedAt time.Time      `db:"updated_at"`
	// TaskCount counts active (non-archived) tasks; ArchivedTaskCount the archived ones, which a
	// delete moves too.
	TaskCount         int `db:"task_count"`
	ArchivedTaskCount int `db:"archived_task_count"`
}

// TaskBoardLegacyValue is what task.board holds for a board: its slug when seeded, otherwise
// "custom-<id>" — unique per board, so a rolled-back binary's (board,status,position) arithmetic
// stays per-board correct.
func TaskBoardLegacyValue(id int, slug sql.NullString) TaskBoard {
	if slug.Valid && slug.String != "" {
		return TaskBoard(slug.String)
	}
	return TaskBoard("custom-" + strconv.Itoa(id))
}

// TaskStatus is the kanban column a task sits in.
type TaskStatus string

const (
	TaskStatusBacklog    TaskStatus = "backlog"
	TaskStatusTodo       TaskStatus = "todo"
	TaskStatusInProgress TaskStatus = "in_progress"
	TaskStatusReview     TaskStatus = "review"
	TaskStatusDone       TaskStatus = "done"
)

// ValidTaskStatuses is the set of accepted task statuses.
var ValidTaskStatuses = map[TaskStatus]bool{
	TaskStatusBacklog:    true,
	TaskStatusTodo:       true,
	TaskStatusInProgress: true,
	TaskStatusReview:     true,
	TaskStatusDone:       true,
}

// TaskPriority is a task's priority; unknown = unset.
type TaskPriority string

const (
	TaskPriorityUnknown TaskPriority = "unknown"
	TaskPriorityLow     TaskPriority = "low"
	TaskPriorityMedium  TaskPriority = "medium"
	TaskPriorityHigh    TaskPriority = "high"
	TaskPriorityUrgent  TaskPriority = "urgent"
)

// ValidTaskPriorities is the set of accepted task priorities.
var ValidTaskPriorities = map[TaskPriority]bool{
	TaskPriorityUnknown: true,
	TaskPriorityLow:     true,
	TaskPriorityMedium:  true,
	TaskPriorityHigh:    true,
	TaskPriorityUrgent:  true,
}

// TaskInsert is the writable CONTENT of a task. Placement (board/status/position)
// and server-stamped fields (id, created_by, timestamps) live on Task, not here.
type TaskInsert struct {
	Title       string         `db:"title"`
	Description sql.NullString `db:"description"`
	// DescriptionRestore: this write puts back the text of an older description version
	// (UpdateTaskRequest.description_restore). Not a column of task: the history recorder writes it
	// as its own version (task_description_version.restored, 0511).
	DescriptionRestore bool `db:"-"`
	// Assignees — ИСПОЛНИТЕЛИ КАРТОЧКИ, список без «главного» (task_assignee, 0337). Порядок = порядок
	// показа. Заменяются целиком при сохранении, как Labels.
	//
	// Поля Assignee здесь БОЛЬШЕ НЕТ, и колонка task.assignee этим кодом не читается и не пишется.
	// Она осиротела и ждёт отдельной миграции на снос — internal/store/sql/README-pending-drops.md.
	// На проводе поле assignee живёт ещё один релиз алиасом совместимости (см. dto).
	Assignees       []string       `db:"-"`
	Priority        TaskPriority   `db:"priority"`
	DueDate         sql.NullTime   `db:"due_date"`
	StartDate       sql.NullTime   `db:"start_date"` // planned start (manual); actual start is Task.StartedAt
	TechCardId      sql.NullInt32  `db:"tech_card_id"`
	ProductId       sql.NullInt32  `db:"product_id"`
	OrderUuid       sql.NullString `db:"order_uuid"`
	ArchiveId       sql.NullInt32  `db:"archive_id"`
	FittingId       sql.NullInt32  `db:"fitting_id"`
	ProductionRunId sql.NullInt32  `db:"production_run_id"`
	SampleId        sql.NullInt32  `db:"sample_id"`
	// ProjectTopicId — ВОСЬМАЯ глубокая ссылка (0322): проект библиотеки файлов, в котором
	// происходит эта работа. Колонка, а не вторая таблица связи: задача — единица работы, и работа
	// происходит в ОДНОМ контексте, в отличие от связи «проект ↔ стиль» (0321), где множественны
	// обе стороны.
	//
	// Указывать можно только тему kind='project'. Проверяется в сторе внутри пишущей транзакции —
	// не CHECK'ом (он проверяет всю историю и останавливает старт прода) и не внешним ключом (тема
	// СУЩЕСТВУЕТ, она просто ярлык, и ключ на это не срабатывает вовсе).
	ProjectTopicId sql.NullInt32 `db:"project_topic_id"`
	Labels         []string      `db:"-"`
	MediaIds       []int         `db:"-"`
	// FileIds are library files attached to the card. Separate from MediaIds
	// because the two live in different buckets with opposite privacy: media is
	// public-read on the CDN (it ships to the storefront), library files are
	// private and only ever leave through a short-lived presigned url. The UI
	// merges both into one "attachments" list — the split is a storage fact, not
	// something a person should have to think about.
	FileIds []int `db:"-"`
	// MediaAnnotations — указания, нарисованные на прикреплённых картинках (0313). Живут рядом с
	// MediaIds и заменяются вместе с ними: набор без своей картинки нельзя ни увидеть, ни убрать,
	// поэтому dto отбрасывает такие на входе, а стор пишет наборы строками той же полной замены.
	MediaAnnotations []TaskMediaAnnotations `db:"-"`
}

// TaskMediaAnnotations — указания одной прикреплённой картинки карточки.
//
// ТОТ ЖЕ ПРИМИТИВ, ЧТО НА ЭСКИЗЕ ТЕХ-КАРТЫ И НА СНИМКЕ ШАГА СБОРКИ: TechCardAnnotation, вместе с её
// видами, точками, цветом, пунктиром и штриховкой. Имя типа историческое — указание в системе ОДНО
// (довод 0308/0309), и второй набор видов ради задачи развёл бы их на первой же правке.
//
// PieceLineKey/PieceLineKeys здесь ВСЕГДА пусты: деталей кроя у карточки канбана нет — ни выбрать,
// ни показать, — и dto очищает их на входе, чтобы висящий ключ чужой тех-карты однажды не напечатали.
type TaskMediaAnnotations struct {
	MediaId     int
	Annotations []TechCardAnnotation
}

// Task is a stored kanban card: content (TaskInsert) + placement + resolved media
// + server-stamped identity/timestamps.
type Task struct {
	Id int `db:"id"`
	TaskInsert
	// Board is the legacy enum string (see TaskBoard); BoardId is the placement. On AddTask the
	// store resolves the board from BoardRef and fills both.
	Board   TaskBoard `db:"board"`
	BoardId int       `db:"board_id"`
	// BoardNumber is the task's number within its board (67 in LEK-67), 0502; NULL = not numbered
	// yet (inserted by an older binary). Ticker is "<board ticker>-<number>", resolved on read.
	BoardNumber sql.NullInt32 `db:"board_number"`
	Ticker      string        `db:"-"`
	BoardRef    TaskBoardRef  `db:"-"`
	Status      TaskStatus    `db:"status"`
	Position    int           `db:"position"`
	Media       []MediaFull   `db:"-"`
	// Files are the resolved library attachments. Resolved by the handler rather
	// than the task store, so the task store never has to know the files store.
	Files     []LibraryFile `db:"-"`
	CreatedBy string        `db:"created_by"`
	CreatedAt time.Time     `db:"created_at"`
	UpdatedAt time.Time     `db:"updated_at"`
	// ArchivedAt is the soft-archive marker: Valid = archived (hidden from the
	// board and default list, but restorable); invalid/NULL = active.
	ArchivedAt sql.NullTime `db:"archived_at"`
	// StartedAt is the actual start: server-stamped the first time the card enters
	// in_progress, never cleared afterwards. Invalid/NULL = not started yet.
	StartedAt sql.NullTime        `db:"started_at"`
	Checklist []TaskChecklistItem `db:"-"`
	// ParentTaskId — родитель-сабтаска (0338). Invalid/NULL = верхний уровень. Меняется ТОЛЬКО через
	// SetTaskParent (и задаётся при AddTask), никогда не приезжает внутри TaskInsert.
	ParentTaskId sql.NullInt32 `db:"parent_task_id"`
	// Links — все связи карточки, обе стороны blocks плюс relates, со ВТОРЫМ КОНЦОМ уже разрешённым.
	Links []TaskLink `db:"-"`
	// FolderIds — library folders attached to the card (0503), in display order. Written ONLY by
	// SetTaskFolders, never inside TaskInsert (UpdateTask replaces content wholesale).
	FolderIds []int `db:"-"`
	// SubtaskTotal/SubtaskDone — свёртка АКТИВНЫХ (незаархивированных) детей для карточки на доске.
	SubtaskTotal int `db:"-"`
	SubtaskDone  int `db:"-"`
	// StatusHistory is detail-only audit data. It deliberately does not live on common.Task because
	// that message is reused in heavy lists and durable snapshots; admin.GetTaskResponse owns the
	// wire field. Old tasks receive one synthetic creation entry with both statuses unknown.
	StatusHistory []TaskStatusChange `db:"-"`
	// Match is list-only search metadata. It is populated only for a non-empty ListTasks query and
	// deliberately stays outside common.Task, which is also used in durable snapshots.
	Match *TaskMatch `db:"-"`
}

// TaskMatch identifies the first field that matched a ListTasks query. Field is one of
// title|description|id|ticker|comment|checklist. Title/id carry an empty snippet.
type TaskMatch struct {
	TaskId  int
	Field   string
	Snippet string
}

// TaskStatusChange is one status transition. FromStatus is NULL for a real initial row and for
// migration 0419's approximate legacy DONE row; Approximate distinguishes those meanings. A
// synthetic legacy creation row has both FromStatus invalid and ToStatus empty because the task's
// initial pre-deploy status cannot be recovered.
type TaskStatusChange struct {
	Id          int            `db:"id"`
	TaskId      int            `db:"task_id"`
	FromStatus  sql.NullString `db:"from_status"`
	ToStatus    TaskStatus     `db:"to_status"`
	ChangedBy   string         `db:"changed_by"`
	ChangedAt   time.Time      `db:"changed_at"`
	Approximate bool           `db:"approximate"`
}

// TaskClosed is the latest transition into DONE for one currently-DONE task. It is list-only
// projection data, not part of Task, because Task is persisted in snapshots and a closing fact is
// meaningful only while the card remains in DONE.
type TaskClosed struct {
	TaskId      int       `db:"task_id"`
	ClosedAt    time.Time `db:"closed_at"`
	ClosedBy    string    `db:"closed_by"`
	Approximate bool      `db:"approximate"`
}

// TaskTiming is the latest transition into a task's current status. Approximate is copied from
// that history row, or true when the timestamp falls back to started_at/updated_at for legacy data.
type TaskTiming struct {
	TaskId      int       `db:"task_id"`
	StatusSince time.Time `db:"status_since"`
	Approximate bool      `db:"approximate"`
}

// TaskLinkKind — вид связи В ХРАНИЛИЩЕ. Их ДВА, и это не сокращение контракта: BLOCKED_BY на проводе
// это blocks, прочитанный с другого конца, а не третий вид строки. Одна строка на факт — иначе пара
// могла бы полусуществовать.
type TaskLinkKind string

const (
	TaskLinkKindBlocks  TaskLinkKind = "blocks"
	TaskLinkKindRelates TaskLinkKind = "relates"
)

// ValidTaskLinkKinds is the set of accepted stored link kinds (mirrors chk_task_link_kind).
var ValidTaskLinkKinds = map[TaskLinkKind]bool{
	TaskLinkKindBlocks:  true,
	TaskLinkKindRelates: true,
}

// TaskLinkRole — вид связи С ТОЧКИ ЗРЕНИЯ карточки, в чьём списке эта строка едет. Отличается от
// TaskLinkKind ровно на BlockedBy: он и есть blocks, прочитанный со стороны блокируемой задачи.
type TaskLinkRole string

const (
	TaskLinkRoleBlocks    TaskLinkRole = "blocks"
	TaskLinkRoleBlockedBy TaskLinkRole = "blocked_by"
	TaskLinkRoleRelates   TaskLinkRole = "relates"
)

// TaskLink — одна связь, как её рисует карточка: второй конец уже разрешён в
// заголовок/статус/доску/исполнителей.
type TaskLink struct {
	// OwnerTaskId — карточка, в чьём списке едет строка (для группировки батч-чтения).
	OwnerTaskId int `db:"owner_task_id"`
	// TaskId — ВТОРОЙ конец связи.
	TaskId    int          `db:"task_id"`
	Role      TaskLinkRole `db:"-"`
	Title     string       `db:"title"`
	Status    TaskStatus   `db:"status"`
	Board     TaskBoard    `db:"board"`
	BoardId   int          `db:"board_id"`
	Archived  bool         `db:"archived"`
	Assignees []string     `db:"-"`
}

// TaskChecklistItem is one row of a task's checklist — a lightweight subtask with
// a done flag. Managed by dedicated add/toggle/delete operations, never wiped by a
// content edit.
type TaskChecklistItem struct {
	Id        int       `db:"id"`
	TaskId    int       `db:"task_id"`
	Content   string    `db:"content"`
	IsDone    bool      `db:"is_done"`
	Position  int       `db:"position"`
	CreatedAt time.Time `db:"created_at"`
}

// LibraryFileTask is one task row AS THE FILE CARD DRAWS IT: the #id pill, the title, the column,
// who is on it and when it is due.
//
// НЕ Task, И ЭТО НЕ ЭКОНОМИЯ ПОЛЕЙ. Task несёт содержимое, чек-лист, разрешённые медиа и СВОИ
// вложения — то есть на каждую задачу, к которой прицеплен файл, пришлось бы резолвить ещё один
// список файлов. Карточка файла рисует строку, а не карточку задачи, и читать надо ровно строку.
type LibraryFileTask struct {
	TaskId int        `db:"id"`
	Title  string     `db:"title"`
	Status TaskStatus `db:"status"`
	// Assignees — все, кто на задаче; пусто = её никто не взял (это состояние, а не пропуск).
	// Дозаполняется батч-запросом по собранным id, как и у доски: колонки task.assignee этот код
	// больше не читает (см. README-pending-drops.md).
	Assignees []string `db:"-"`
	// DueDate invalid/NULL = срока нет. У строки тогда просто нет даты — не «сегодня».
	DueDate sql.NullTime `db:"due_date"`
	// Board is the department lane, чтобы строка говорила, ГДЕ живёт работа: один и тот же файл
	// висит на задачах из разных досок одновременно.
	Board   TaskBoard `db:"board"`
	BoardId int       `db:"board_id"`
}

// TaskListFilter narrows a ListTasks query. Zero-value fields are "no filter".
type TaskListFilter struct {
	BoardId int        // 0 = no filter; wins over Board
	Board   TaskBoard  // legacy enum slug; "" = all boards
	Status  TaskStatus // "" = all columns
	// Assignee — ЧЛЕНСТВО в списке исполнителей, а не равенство одному полю: «мои» находит и
	// задачи, где я второй. "" = any assignee.
	Assignee        string
	TechCardId      int    // 0 = no filter
	ProductId       int    // 0 = no filter
	OrderUuid       string // "" = no filter
	ArchiveId       int    // 0 = no filter
	FittingId       int    // 0 = no filter
	ProductionRunId int    // 0 = no filter
	SampleId        int    // 0 = no filter
	// ProjectTopicId отвечает на ОБРАТНЫЙ вопрос фазы 0322 — «какие задачи у этого проекта».
	// Фильтр существующего списка, а не отдельный RPC: это тот же список задач, просто суженный, и
	// второй путь к тем же данным завёл бы вторые права, которым нечем помешать разойтись.
	ProjectTopicId int // 0 = no filter
	// ParentTaskId — «сабтаски этой задачи». Фильтр того же списка, а не отдельный RPC (доктрина
	// 0322: не заводить второй путь к тем же данным). 0 = no filter.
	ParentTaskId    int
	IncludeArchived bool         // false = active only (default); true = include archived
	Query           string       // blank = no search
	ClosedFrom      sql.NullTime // latest DONE transition >= this instant; also forces current DONE
	ClosedTo        sql.NullTime // latest DONE transition < this instant; also forces current DONE
	Limit           int
	Offset          int
	OrderFactor     OrderFactor
}

// TaskCommentInsert is the writable payload for a task comment. Author is stamped
// server-side from the caller's JWT, not carried here.
type TaskCommentInsert struct {
	TaskId int    `db:"task_id"`
	Body   string `db:"body"`
}

// TaskDescriptionVersion is one edit session of a task description (0504): autosaves of the same
// author within TaskDescriptionSessionWindow of the previous save update the same row. A restore
// is always a row of its own and never takes later saves (Restored, 0511). The author
// pair is the one TaskComment carries.
type TaskDescriptionVersion struct {
	Id          int           `db:"id"`
	TaskId      int           `db:"task_id"`
	Author      string        `db:"author"`    // username as of writing; "" = unknown (backfill)
	AuthorId    sql.NullInt32 `db:"author_id"` // live link to the account; NULL = gone or unknown
	Description string        `db:"description"`
	Restored    bool          `db:"restored"` // a restore of an older version, its own row (0511)
	CreatedAt   time.Time     `db:"created_at"`
	UpdatedAt   time.Time     `db:"updated_at"`
}

// TaskDescriptionSessionWindow is how long after the latest save of the same author a description
// write still belongs to that edit session (updates the latest version instead of adding one).
const TaskDescriptionSessionWindow = 10 * time.Minute

// TaskComment is a stored comment on a task.
type TaskComment struct {
	Id     int    `db:"id"`
	TaskId int    `db:"task_id"`
	Author string `db:"author"` // username НА МОМЕНТ ПИСЬМА: строка-факт, переживает удаление аккаунта
	// AuthorId — ЖИВАЯ ссылка на аккаунт автора (0339). Invalid/NULL = аккаунта больше нет.
	//
	// Право «удалить свою реплику» требует ИМЕННО ПАРЫ «имя совпало И ссылка жива»: UNIQUE на
	// admins.username освобождает имя при удалении аккаунта, и новый однофамилец совпал бы по строке
	// со всей перепиской прежнего. Тот же гейт и тот же довод, что у LibraryFileComment (0316).
	AuthorId  sql.NullInt32 `db:"author_id"`
	Body      string        `db:"body"`
	CreatedAt time.Time     `db:"created_at"`
}

// TaskPreview is what a shared task link shows to a messenger (og tags and the card picture): the
// ticker, title, board name, column and deadline. Nothing else of the task leaves the team.
type TaskPreview struct {
	Ticker    string
	Title     string
	BoardName string
	Status    TaskStatus
	DueDate   sql.NullTime
}
