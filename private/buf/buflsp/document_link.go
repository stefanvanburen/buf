// Copyright 2020-2026 Buf Technologies, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package buflsp

import (
	"cmp"
	"slices"
	"strings"

	"github.com/bufbuild/buf/private/bufpkg/bufconnect"
	"github.com/bufbuild/buf/private/bufpkg/bufmodule"
	"github.com/bufbuild/buf/private/bufpkg/bufparse"
	"github.com/bufbuild/protocompile/experimental/ast"
	"github.com/bufbuild/protocompile/experimental/source"
	"github.com/bufbuild/protocompile/experimental/token"
	"github.com/yuin/goldmark"
	mdast "github.com/yuin/goldmark/ast"
	mdtext "github.com/yuin/goldmark/text"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const (
	// bsrTabTypeDocs is the BSR docs tab type.
	bsrTabTypeDocs = "docs"
	// bsrTabTypeFile is the BSR file (code) tab type.
	bsrTabTypeFile = "file"
)

// documentLink generates document links for imports and URLs in comments.
// For imports from BSR modules, this creates links to <remote>/<owner>/<module>/file/main:<file-path>.
// For WKT imports, this creates links to buf.build/protocolbuffers/wellknowntypes/file/main:<file-path>.
// For local imports without module names, it links to the local file.
// For https:// URLs found in comments, it creates clickable links to those URLs.
func (s *server) documentLink(file *file) []protocol.DocumentLink {
	var links []protocol.DocumentLink

	// Create links for import statements
	for _, symbol := range file.symbols {
		if imported, ok := symbol.kind.(*imported); ok && imported.file != nil {
			var targetURI uri.URI

			// Check if this is a Well-Known Type (WKT)
			if imported.file.IsWKT() && imported.file.objectInfo != nil {
				bsrHost := bufconnect.DefaultRemote + "/protocolbuffers/wellknowntypes"
				filePath := imported.file.objectInfo.Path()
				url := "https://" + bsrHost + "/file/main:" + filePath
				targetURI = uri.URI(url)
			} else if file.workspace != nil && imported.file.objectInfo != nil {
				// Try to get BSR module information for non-WKT imports
				module := file.workspace.GetModule(imported.file.uri)
				filePath := imported.file.objectInfo.Path()
				url := bsrURL(module, filePath, "", bsrTabTypeFile)
				if url != "" {
					targetURI = uri.URI(url)
				}
			}

			// Fall back to local file link if no BSR module information
			if targetURI == "" {
				targetURI = imported.file.uri
			}

			links = append(links, protocol.DocumentLink{
				Range:  reportSpanToProtocolRange(symbol.span),
				Target: new(targetURI),
			})
		}
	}

	// Add links for URLs in comments
	if file.ir != nil {
		if astFile := file.ir.AST(); astFile != nil {
			links = append(links, s.findURLLinksInComments(astFile)...)
		}
	}

	return links
}

// bsrRefDocURL builds a BSR page URL from a parsed reference.
// When ref.Ref() is non-empty, the URL points to the versioned /docs/<ref> page.
func bsrRefDocURL(ref bufparse.Ref) string {
	fn := ref.FullName()
	url := "https://" + fn.Registry() + "/" + fn.Owner() + "/" + fn.Name()
	if ref.Ref() != "" {
		url += "/docs/" + ref.Ref()
	}
	return url
}

// bsrRemotePluginURL builds a BSR page URL from a parsed remote (code
// generation) plugin reference. Plugin pages have no /docs/<ref> route, so
// when ref.Ref() is non-empty the version is passed as ?version=<ref>.
func bsrRemotePluginURL(ref bufparse.Ref) string {
	fn := ref.FullName()
	url := "https://" + fn.Registry() + "/" + fn.Owner() + "/" + fn.Name()
	if ref.Ref() != "" {
		url += "?version=" + ref.Ref()
	}
	return url
}

// bsrURL constructs a BSR URL for a module.
// Returns an empty string if the module has no FullName.
// tabType should be bsrTabTypeDocs or bsrTabTypeFile.
// For docs tab: https://remote/owner/name/docs/main:package#anchor
// For file tab: https://remote/owner/name/file/main:filePath
func bsrURL(module bufmodule.Module, pathOrPackage string, anchor string, tabType string) string {
	if module == nil {
		return ""
	}
	fullName := module.FullName()
	if fullName == nil {
		return ""
	}

	registry := fullName.Registry()
	owner := fullName.Owner()
	name := fullName.Name()

	// Default to buf.build if no remote or if it's the default remote
	if registry == "" {
		registry = bufconnect.DefaultRemote
	}

	url := "https://" + registry + "/" + owner + "/" + name + "/" + tabType + "/main:" + pathOrPackage
	if anchor != "" {
		url += "#" + anchor
	}
	return url
}

// findURLLinksInComments extracts document links from comments, parsed as
// Markdown: the text of each Markdown link to an https:// URL, and each bare
// https:// URL outside code and Markdown links.
func (s *server) findURLLinksInComments(astFile *ast.File) []protocol.DocumentLink {
	var links []protocol.DocumentLink
	for _, block := range commentBlocks(astFile) {
		links = append(links, s.commentBlockLinks(block)...)
	}
	return links
}

// commentBlockLinks returns the document links in block, in order.
func (s *server) commentBlockLinks(block commentBlock) []protocol.DocumentLink {
	markdown := parseCommentMarkdown(block.text)
	links := markdown.links
	for _, match := range s.httpsURLRegex.FindAllStringIndex(block.text, -1) {
		if markdown.isSkipped(match[0], match[1]) {
			continue
		}
		links = append(links, commentLink{start: match[0], end: match[1], url: block.text[match[0]:match[1]]})
	}
	slices.SortFunc(links, func(a, b commentLink) int { return cmp.Compare(a.start, b.start) })
	documentLinks := make([]protocol.DocumentLink, 0, len(links))
	for _, link := range links {
		documentLinks = append(documentLinks, protocol.DocumentLink{
			Range:  reportSpanToProtocolRange(block.span(link.start, link.end)),
			Target: new(uri.URI(link.url)),
		})
	}
	return documentLinks
}

// commentMarkdown is what parsing a comment block as Markdown finds.
type commentMarkdown struct {
	// links holds the Markdown links to https:// URLs.
	links []commentLink
	// skipped holds the ranges of code and Markdown links, which are not
	// searched for bare URLs or symbol references.
	skipped [][2]int
}

// commentLink is a link from the text of a comment block: text[start:end]
// links to url.
type commentLink struct {
	start, end int
	url        string
}

// isSkipped reports whether text[start:end] overlaps code or a Markdown link.
func (m commentMarkdown) isSkipped(start, end int) bool {
	return slices.ContainsFunc(m.skipped, func(r [2]int) bool { return start < r[1] && r[0] < end })
}

// parseCommentMarkdown parses the text of a comment block as Markdown.
func parseCommentMarkdown(text string) commentMarkdown {
	var markdown commentMarkdown
	_ = mdast.Walk(goldmark.DefaultParser().Parse(mdtext.NewReader([]byte(text))), func(node mdast.Node, entering bool) (mdast.WalkStatus, error) {
		if !entering {
			return mdast.WalkContinue, nil
		}
		switch node := node.(type) {
		case *mdast.FencedCodeBlock, *mdast.CodeBlock:
			lines := node.Lines()
			if lines.Len() > 0 {
				markdown.skipped = append(markdown.skipped, [2]int{lines.At(0).Start, lines.At(lines.Len() - 1).Stop})
			}
		case *mdast.CodeSpan:
			if start, end, ok := markdownTextRange(node); ok {
				markdown.skipped = append(markdown.skipped, [2]int{start, end})
			}
			return mdast.WalkSkipChildren, nil
		case *mdast.Link:
			start, end, ok := markdownTextRange(node)
			if !ok {
				return mdast.WalkSkipChildren, nil
			}
			url := string(node.Destination)
			if strings.HasPrefix(url, "https://") {
				markdown.links = append(markdown.links, commentLink{start: start, end: end, url: url})
			}
			skipEnd := end
			if i := strings.Index(text[end:], url); url != "" && i >= 0 {
				skipEnd = end + i + len(url)
			}
			markdown.skipped = append(markdown.skipped, [2]int{start, skipEnd})
			return mdast.WalkSkipChildren, nil
		}
		return mdast.WalkContinue, nil
	})
	return markdown
}

// markdownTextRange returns the range of the source text of the Markdown text
// nodes under node.
func markdownTextRange(node mdast.Node) (start, end int, ok bool) {
	_ = mdast.Walk(node, func(child mdast.Node, entering bool) (mdast.WalkStatus, error) {
		if text, isText := child.(*mdast.Text); isText && entering {
			if !ok || text.Segment.Start < start {
				start = text.Segment.Start
			}
			end = max(end, text.Segment.Stop)
			ok = true
		}
		return mdast.WalkContinue, nil
	})
	return start, end, ok
}

// commentBlock is the Markdown text of a block comment or of a run of line
// comments on adjacent lines, without the comment delimiters.
type commentBlock struct {
	file *source.File
	text string
	// lines holds the offset of each line in text and in file.
	lines []commentBlockLine
}

type commentBlockLine struct {
	textStart, fileStart int
}

// span returns the span of file holding text[start:end].
func (b commentBlock) span(start, end int) source.Span {
	return source.Span{File: b.file, Start: b.fileOffset(start), End: b.fileOffset(end)}
}

// textOffset returns the offset in b.text of fileOffset, or false if
// fileOffset is not in b's text.
func (b commentBlock) textOffset(fileOffset int) (int, bool) {
	for i, line := range b.lines {
		lineEnd := len(b.text)
		if i+1 < len(b.lines) {
			lineEnd = b.lines[i+1].textStart - 1
		}
		if fileOffset >= line.fileStart && fileOffset <= line.fileStart+lineEnd-line.textStart {
			return line.textStart + fileOffset - line.fileStart, true
		}
	}
	return 0, false
}

func (b commentBlock) fileOffset(offset int) int {
	i, found := slices.BinarySearchFunc(b.lines, offset, func(line commentBlockLine, offset int) int {
		return cmp.Compare(line.textStart, offset)
	})
	if !found {
		i--
	}
	return b.lines[i].fileStart + offset - b.lines[i].textStart
}

// commentBlocks returns the comment blocks of astFile.
func commentBlocks(astFile *ast.File) []commentBlock {
	var (
		blocks []commentBlock
		// open reports whether the last block is a run of line comments that
		// the next line comment continues.
		open     bool
		newlines int
	)
	for tok := range astFile.Stream().All() {
		switch tok.Kind() {
		case token.Space:
			newlines += strings.Count(tok.Text(), "\n")
		case token.Comment:
			span := tok.Span()
			comment, isLine := strings.CutPrefix(tok.Text(), "//")
			if !isLine {
				comment = strings.TrimSuffix(strings.TrimPrefix(tok.Text(), "/*"), "*/")
			}
			content := strings.TrimRight(comment, "\r\n")
			line := commentBlockLine{fileStart: span.Start + 2}
			if isLine && open && newlines <= 1 {
				block := &blocks[len(blocks)-1]
				block.text += "\n"
				line.textStart = len(block.text)
				block.text += content
				block.lines = append(block.lines, line)
			} else {
				blocks = append(blocks, commentBlock{file: span.File, text: content, lines: []commentBlockLine{line}})
			}
			open = isLine
			newlines = strings.Count(comment, "\n")
		default:
			open = false
		}
	}
	return blocks
}
