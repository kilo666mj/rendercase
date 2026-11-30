package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kilo666mj/rendercase/internal/securetoken"
	"github.com/kilo666mj/rendercase/internal/store"
)

// publishStaged publishes an in-memory bundle as the next version of an
// existing artifact, through the same staging and validation as an upload.
// extra carries the live snapshot fields of the commit.
func (s *Server) publishStaged(ctx context.Context, user store.User, artifactID, title string, bundle []byte, extra *store.CommitInput) (store.Artifact, store.Version, error) {
	id, err := securetoken.ID()
	if err != nil {
		return store.Artifact{}, store.Version{}, err
	}
	_, hash, err := securetoken.Secret()
	if err != nil {
		return store.Artifact{}, store.Version{}, err
	}
	const entrypoint = "index.html"
	upload := store.Upload{ID: id, ArtifactID: artifactID, CreatedBy: user.ID, Title: title, Entrypoint: entrypoint, TokenHash: hash, ExpiresAt: time.Now().Add(s.cfg.UploadTTL)}
	if err = s.db.CreateUpload(ctx, upload); err != nil {
		return store.Artifact{}, store.Version{}, err
	}
	staged, err := s.blobs.StageZIP(ctx, id, title, entrypoint, bytes.NewReader(bundle))
	if err != nil {
		return store.Artifact{}, store.Version{}, err
	}
	manifest, err := json.Marshal(staged.Manifest)
	if err == nil {
		err = s.db.MarkUploadStaged(ctx, id, hash, manifest, staged.Digest, staged.Bytes)
	}
	if err != nil {
		_ = s.blobs.RemoveStage(id)
		return store.Artifact{}, store.Version{}, err
	}
	objectDir, err := s.blobs.PublishUpload(ctx, staged, artifactID)
	if err != nil {
		return store.Artifact{}, store.Version{}, err
	}
	in := store.CommitInput{UploadID: id, UserID: user.ID, ArtifactID: artifactID, Title: title, Entrypoint: entrypoint, ObjectDir: objectDir,
		Manifest: manifest, ManifestSHA256: staged.Digest, ByteSize: staged.Bytes, FileCount: len(staged.Manifest.Files)}
	if extra != nil {
		in.LiveSnapshot, in.LiveSnapshotSeq, in.LiveFinish = extra.LiveSnapshot, extra.LiveSnapshotSeq, extra.LiveFinish
	}
	return s.db.CommitVersion(ctx, in)
}

func liveAttrsOf(b store.LiveBlock) liveAttrs {
	var a liveAttrs
	_ = json.Unmarshal(b.Attrs, &a)
	return a
}

func liveInt(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

var liveLinkPattern = regexp.MustCompile(`^\[([^\]\n]+)\]\((https?://[^\s()<>"]+)\)`)

// liveInlineHTML renders the inline Markdown subset: `code`, **bold**,
// *italic* and [label](http/https url). Everything else is escaped literally.
// live.js implements the same grammar for the editor.
func liveInlineHTML(text string) string {
	var out strings.Builder
	plain := 0
	flush := func(end int) {
		out.WriteString(html.EscapeString(text[plain:end]))
	}
	for i := 0; i < len(text); {
		rest := text[i:]
		switch {
		case rest[0] == '`':
			if end := strings.IndexByte(rest[1:], '`'); end > 0 {
				flush(i)
				out.WriteString("<code>" + html.EscapeString(rest[1:1+end]) + "</code>")
				i += end + 2
				plain = i
				continue
			}
		case strings.HasPrefix(rest, "**"):
			if end := strings.Index(rest[2:], "**"); end > 0 {
				flush(i)
				out.WriteString("<strong>" + liveInlineHTML(rest[2:2+end]) + "</strong>")
				i += end + 4
				plain = i
				continue
			}
		case rest[0] == '*':
			if end := strings.IndexByte(rest[1:], '*'); end > 0 && rest[1] != ' ' && rest[end] != ' ' {
				flush(i)
				out.WriteString("<em>" + liveInlineHTML(rest[1:1+end]) + "</em>")
				i += end + 2
				plain = i
				continue
			}
		case rest[0] == '[':
			if m := liveLinkPattern.FindStringSubmatch(rest); m != nil {
				flush(i)
				out.WriteString(`<a href="` + html.EscapeString(m[2]) + `" rel="noopener noreferrer">` + html.EscapeString(m[1]) + "</a>")
				i += len(m[0])
				plain = i
				continue
			}
		}
		i++
	}
	flush(len(text))
	return out.String()
}

const liveSnapshotCSS = `:root{color-scheme:light dark}*{box-sizing:border-box}body{margin:0;background:%[1]s;color:%[3]s;font:16px/1.6 system-ui,-apple-system,"Segoe UI",sans-serif}
main{max-width:820px;margin:0 auto;padding:40px 22px 80px}header{border-bottom:1px solid %[4]s55;margin-bottom:24px;padding-bottom:14px}
h1.title{font-size:30px;line-height:1.2;margin:0 0 6px}p.meta{color:%[4]s;font-size:13px;margin:0}
h1,h2,h3{line-height:1.25;margin:26px 0 8px}h1{font-size:25px}h2{font-size:21px}h3{font-size:17px}
p,.li{margin:6px 0;overflow-wrap:anywhere}.li{display:flex;gap:10px}.li>.mark{color:%[5]s;flex:none;min-width:1.4em;text-align:right}
.i1{margin-left:26px}.i2{margin-left:52px}.i3{margin-left:78px}.done>.text{color:%[4]s;text-decoration:line-through}
blockquote{border-left:3px solid %[5]s;color:%[4]s;margin:10px 0;padding:2px 14px;white-space:pre-wrap}
pre{background:%[2]s;border:1px solid %[4]s44;border-radius:8px;overflow:auto;padding:12px 14px}code{background:%[2]s;border-radius:4px;font:.9em ui-monospace,SFMono-Regular,Menlo,monospace;padding:1px 4px}pre code{background:none;padding:0}
hr{border:0;border-top:1px solid %[4]s66;margin:22px 0}a{color:%[5]s}strong{font-weight:700}`

func liveSnapshotHTML(doc store.LiveDoc, blocks []store.LiveBlock, b store.Branding) string {
	var out strings.Builder
	title := html.EscapeString(doc.Title)
	out.WriteString("<!doctype html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n<meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">\n<title>" + title + "</title>\n<style>")
	fmt.Fprintf(&out, liveSnapshotCSS, b.BackgroundColor, b.PanelColor, b.TextColor, b.MutedColor, b.PrimaryColor)
	out.WriteString("</style>\n</head>\n<body>\n<main>\n<header><h1 class=\"title\">" + title + "</h1><p class=\"meta\">Notes · " + strconv.Itoa(len(blocks)) + " blocks</p></header>\n")
	numbers := [4]int{}
	for _, blk := range blocks {
		attrs := liveAttrsOf(blk)
		indent := min(max(liveInt(attrs.Indent), 0), 3)
		id := html.EscapeString(blk.ID)
		inline := liveInlineHTML(blk.Text)
		if blk.Type == "numbered" {
			numbers[indent]++
			for deeper := indent + 1; deeper < len(numbers); deeper++ {
				numbers[deeper] = 0
			}
		} else if blk.Type != "bullet" && blk.Type != "todo" {
			numbers = [4]int{}
		} else {
			for deeper := indent; deeper < len(numbers); deeper++ {
				numbers[deeper] = 0
			}
		}
		item := func(mark, extra string) {
			fmt.Fprintf(&out, "<div class=\"li i%d%s\" id=\"%s\"><span class=\"mark\">%s</span><span class=\"text\">%s</span></div>\n", indent, extra, id, mark, inline)
		}
		switch blk.Type {
		case "heading":
			level := min(max(liveInt(attrs.Level), 1), 3)
			fmt.Fprintf(&out, "<h%d id=\"%s\">%s</h%d>\n", level, id, inline, level)
		case "bullet":
			item("•", "")
		case "numbered":
			item(strconv.Itoa(numbers[indent])+".", "")
		case "todo":
			if attrs.Checked != nil && *attrs.Checked {
				item("☑", " done")
			} else {
				item("☐", "")
			}
		case "quote":
			fmt.Fprintf(&out, "<blockquote id=\"%s\">%s</blockquote>\n", id, inline)
		case "code":
			fmt.Fprintf(&out, "<pre id=\"%s\"><code>%s</code></pre>\n", id, html.EscapeString(blk.Text))
		case "divider":
			fmt.Fprintf(&out, "<hr id=\"%s\">\n", id)
		default:
			fmt.Fprintf(&out, "<p id=\"%s\">%s</p>\n", id, inline)
		}
	}
	out.WriteString("</main>\n</body>\n</html>\n")
	return out.String()
}

func liveSnapshotMarkdown(doc store.LiveDoc, blocks []store.LiveBlock) string {
	var out strings.Builder
	out.WriteString("# " + doc.Title + "\n")
	previous := ""
	for _, blk := range blocks {
		attrs := liveAttrsOf(blk)
		pad := strings.Repeat("  ", min(max(liveInt(attrs.Indent), 0), 3))
		list := blk.Type == "bullet" || blk.Type == "numbered" || blk.Type == "todo"
		if !list || previous != "list" {
			out.WriteString("\n")
		}
		previous = ""
		if list {
			previous = "list"
		}
		switch blk.Type {
		case "heading":
			out.WriteString(strings.Repeat("#", min(max(liveInt(attrs.Level), 1), 3)+1) + " " + blk.Text + "\n")
		case "bullet":
			out.WriteString(pad + "- " + blk.Text + "\n")
		case "numbered":
			out.WriteString(pad + "1. " + blk.Text + "\n")
		case "todo":
			box := "[ ]"
			if attrs.Checked != nil && *attrs.Checked {
				box = "[x]"
			}
			out.WriteString(pad + "- " + box + " " + blk.Text + "\n")
		case "quote":
			out.WriteString("> " + strings.ReplaceAll(blk.Text, "\n", "\n> ") + "\n")
		case "code":
			fence := "```"
			for strings.Contains(blk.Text, fence) {
				fence += "`"
			}
			out.WriteString(fence + "\n" + blk.Text + "\n" + fence + "\n")
		case "divider":
			out.WriteString("---\n")
		default:
			out.WriteString(blk.Text + "\n")
		}
	}
	return out.String()
}

type liveSnapshotBlock struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Attrs     json.RawMessage `json:"attrs"`
	Origin    string          `json:"origin"`
	CreatedBy string          `json:"created_by"`
	UpdatedBy string          `json:"updated_by"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// renderLiveBundle builds the snapshot ZIP: static HTML with no script, the
// same notes as Markdown, and the block data.
func renderLiveBundle(doc store.LiveDoc, blocks []store.LiveBlock, branding store.Branding) ([]byte, error) {
	data := struct {
		ArtifactID string              `json:"artifact_id"`
		Title      string              `json:"title"`
		Seq        int64               `json:"seq"`
		Blocks     []liveSnapshotBlock `json:"blocks"`
	}{ArtifactID: doc.ArtifactID, Title: doc.Title, Seq: doc.Seq, Blocks: make([]liveSnapshotBlock, 0, len(blocks))}
	for _, b := range blocks {
		data.Blocks = append(data.Blocks, liveSnapshotBlock{ID: b.ID, Type: b.Type, Text: b.Text, Attrs: b.Attrs, Origin: b.Origin,
			CreatedBy: b.CreatedBy.DisplayName, UpdatedBy: b.UpdatedBy.DisplayName, UpdatedAt: b.UpdatedAt})
	}
	docJSON, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, file := range []struct {
		name string
		body []byte
	}{
		{"index.html", []byte(liveSnapshotHTML(doc, blocks, branding))},
		{"notes.md", []byte(liveSnapshotMarkdown(doc, blocks))},
		{"doc.json", docJSON},
	} {
		w, err := zw.Create(file.name)
		if err != nil {
			return nil, err
		}
		if _, err = w.Write(file.body); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
