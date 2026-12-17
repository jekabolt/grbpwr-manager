package admin

import (
	"context"
	"log/slog"
	"regexp"
	"strings"
	"unicode/utf8"

	authsrv "github.com/jekabolt/grbpwr-manager/internal/apisrv/auth"
	"github.com/jekabolt/grbpwr-manager/internal/entity"
	pb_admin "github.com/jekabolt/grbpwr-manager/proto/gen/admin"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// An @-mention is plain "@username" in the markdown of a comment or a description (K, 0505): the text
// stays readable anywhere it is shown (the panel, the MCP, a copy into a chat), and the editor only
// paints it. The "@" must not follow a letter, digit or one of `_.@/\` so an e-mail address or a URL
// path does not count. The handle may end in '.' or '-' only as punctuation, which is trimmed.
var mentionRe = regexp.MustCompile(`(?:^|[^\p{L}\p{N}_.@/\\])@([\p{L}\p{N}_][\p{L}\p{N}_.\-]*)`)

// The markdown serializer escapes '_' (and sometimes '.' / '-'): "@vlad\_k" is the person vlad_k.
var mdEscapeReplacer = strings.NewReplacer(`\_`, `_`, `\.`, `.`, `\-`, `-`)

const mentionExcerptRunes = 160

type mentionHit struct {
	handle string // as written, lowercased
	pos    int    // byte offset of '@' in the unescaped text
}

// parseMentions returns each handle once (lowercased), first occurrence wins, with its position.
func parseMentions(md string) (string, []mentionHit) {
	text := mdEscapeReplacer.Replace(md)
	seen := map[string]struct{}{}
	var hits []mentionHit
	for _, m := range mentionRe.FindAllStringSubmatchIndex(text, -1) {
		h := strings.ToLower(strings.TrimRight(text[m[2]:m[3]], ".-"))
		if h == "" {
			continue
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		hits = append(hits, mentionHit{handle: h, pos: m[2] - 1})
	}
	return text, hits
}

// mentionExcerpt is the text around pos with whitespace collapsed, about mentionExcerptRunes long.
func mentionExcerpt(text string, pos int) string {
	before := strings.Join(strings.Fields(text[:pos]), " ")
	after := strings.Join(strings.Fields(text[pos:]), " ")
	if before != "" && pos > 0 && strings.ContainsAny(text[pos-1:pos], " \t\n\r") {
		before += " "
	}
	const lead = 40
	prefix := ""
	if n := utf8.RuneCountInString(before); n > lead {
		r := []rune(before)
		before = string(r[n-lead:])
		prefix = "…"
	}
	out := prefix + before + after
	if r := []rune(out); len(r) > mentionExcerptRunes {
		out = string(r[:mentionExcerptRunes]) + "…"
	}
	return out
}

// recordMentions writes a mention for every workspace person named in newText and not in oldText,
// except the author. Best effort: a failure is logged and never fails the save that carried it —
// losing a comment over its notification would be the wrong trade.
func (s *Server) recordMentions(ctx context.Context, taskID, commentID int, author, newText, oldText string) {
	text, hits := parseMentions(newText)
	if len(hits) == 0 {
		return
	}
	_, oldHits := parseMentions(oldText)
	already := make(map[string]struct{}, len(oldHits))
	for _, h := range oldHits {
		already[h.handle] = struct{}{}
	}
	refs, err := s.repo.Admin().ListAdminRefs(ctx)
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't list admins for mentions", slog.String("err", err.Error()))
		return
	}
	people := make(map[string]entity.AdminRef, len(refs))
	for _, r := range refs {
		people[strings.ToLower(r.Username)] = r
	}
	var ms []entity.TaskMentionInsert
	for _, h := range hits {
		if _, ok := already[h.handle]; ok {
			continue
		}
		ref, ok := people[h.handle]
		if !ok || strings.EqualFold(ref.Username, author) {
			continue
		}
		ms = append(ms, entity.TaskMentionInsert{
			TaskId:      taskID,
			CommentId:   commentID,
			MentionedId: ref.Id,
			Mentioned:   ref.Username,
			Author:      author,
			Excerpt:     mentionExcerpt(text, h.pos),
		})
	}
	if len(ms) == 0 {
		return
	}
	if err := s.repo.Tasks().AddTaskMentions(ctx, ms); err != nil {
		slog.Default().ErrorContext(ctx, "can't record task mentions",
			slog.Int("task_id", taskID), slog.String("err", err.Error()))
	}
}

// ListMyMentions returns the caller's mentions, newest first, and the unread count.
func (s *Server) ListMyMentions(ctx context.Context, req *pb_admin.ListMyMentionsRequest) (*pb_admin.ListMyMentionsResponse, error) {
	me := authsrv.GetAdminUsername(ctx)
	if me == "" {
		return &pb_admin.ListMyMentionsResponse{}, nil
	}
	ms, unread, err := s.repo.Tasks().ListTaskMentions(ctx, me, int(req.GetLimit()))
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't list mentions", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't list mentions")
	}
	out := make([]*pb_admin.TaskMention, 0, len(ms))
	for _, m := range ms {
		out = append(out, &pb_admin.TaskMention{
			Id:        int32(m.Id),
			TaskId:    int32(m.TaskId),
			TaskTitle: m.TaskTitle,
			CommentId: m.CommentId.Int32,
			Author:    m.Author,
			Excerpt:   m.Excerpt,
			CreatedAt: timestamppb.New(m.CreatedAt),
			Read:      m.ReadAt.Valid,
		})
	}
	return &pb_admin.ListMyMentionsResponse{Mentions: out, Unread: int32(unread)}, nil
}

// ReadMyMentions marks the caller's mentions read (ids, or all) and returns the unread count left.
func (s *Server) ReadMyMentions(ctx context.Context, req *pb_admin.ReadMyMentionsRequest) (*pb_admin.ReadMyMentionsResponse, error) {
	me := authsrv.GetAdminUsername(ctx)
	if me == "" {
		return &pb_admin.ReadMyMentionsResponse{}, nil
	}
	ids := make([]int, 0, len(req.GetIds()))
	for _, id := range req.GetIds() {
		if id > 0 {
			ids = append(ids, int(id))
		}
	}
	unread, err := s.repo.Tasks().ReadTaskMentions(ctx, me, ids, req.GetAll())
	if err != nil {
		slog.Default().ErrorContext(ctx, "can't read mentions", slog.String("err", err.Error()))
		return nil, status.Error(codes.Internal, "can't read mentions")
	}
	return &pb_admin.ReadMyMentionsResponse{Unread: int32(unread)}, nil
}
