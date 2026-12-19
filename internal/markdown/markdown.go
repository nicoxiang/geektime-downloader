package markdown

import (
	"context"
	"crypto/md5"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/JohannesKaufmann/dom"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/table"
	"golang.org/x/net/html"

	"github.com/nicoxiang/geektime-downloader/internal/geektime"
	"github.com/nicoxiang/geektime-downloader/internal/pkg/downloader"
	"github.com/nicoxiang/geektime-downloader/internal/pkg/filenamify"
	"github.com/nicoxiang/geektime-downloader/internal/pkg/logger"
)

var (
	converterOnce sync.Once
	conv          *converter.Converter
)

// MDExtension ...
const MDExtension = ".md"

// Download article as markdown
func Download(ctx context.Context, rawHTML, title, dir string, aid int) error {
	logger.Infof("Begin download article markdown, articleID: %d, title: %s", aid, title)

	select {
	case <-ctx.Done():
		return context.Canceled
	default:
	}

	markdwonFileName := path.Join(dir, filenamify.Filenamify(title)+MDExtension)

	// step1: parse article html, ConvertString does exactly the same under the hood
	doc, err := html.Parse(strings.NewReader(rawHTML))
	if err != nil {
		logger.Errorf(err, "Failed to parse article html, articleID: %d, title: %s", aid, title)
		return err
	}

	// step2: download images and rewrite <img src> to the local relative path.
	// The converter rewrites/encodes urls (e.g. "*" -> "%2A"), so the url in the
	// html is not necessarily the url found in the markdown. Rewriting the source
	// before converting keeps both sides in sync without touching the markdown.
	if err := downloadImages(ctx, doc, dir, aid); err != nil {
		logger.Errorf(err, "Failed to download article images, articleID: %d, title: %s", aid, title)
		return err
	}

	// step3: convert to md string
	markdown, err := getDefaultConverter().ConvertNode(doc)
	if err != nil {
		logger.Errorf(err, "Failed to convert article html to markdown, articleID: %d, title: %s", aid, title)
		return err
	}

	// step4: write md file
	f, err := os.Create(markdwonFileName)
	if err != nil {
		return err
	}
	defer func() {
		_ = f.Close()
	}()
	if _, err = f.WriteString("# " + title + "\n" + string(markdown)); err != nil {
		return err
	}
	logger.Infof("Finish download article markdown, articleID: %d, title: %s", aid, title)
	return nil
}

// downloadImages downloads every remote <img> of the document and rewrites its
// src to the local relative path, always slash separated so it stays a valid
// markdown link target on every platform.
func downloadImages(ctx context.Context, doc *html.Node, dir string, aid int) error {
	// images/aid/imageName.png
	imagesFolder := filepath.Join(dir, "images", strconv.Itoa(aid))
	// create the folder even when the article has no image at all,
	// the article directory has to exist before the markdown file is created
	if err := os.MkdirAll(imagesFolder, os.ModePerm); err != nil {
		return err
	}

	var imgs []*html.Node
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if dom.NodeName(n) == "img" {
			imgs = append(imgs, n)
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	downloaded := make(map[string]string, len(imgs)) // image url -> local relative path
	usedNames := make(map[string]string, len(imgs))  // file name -> image url

	for _, img := range imgs {
		src := strings.TrimSpace(dom.GetAttributeOr(img, "src", ""))
		if src == "" {
			continue
		}
		if !isRemoteImage(src) {
			// a data uri can not be downloaded, a relative url has no base domain
			if !strings.HasPrefix(strings.ToLower(src), "data:") {
				logger.Warnf("Skip image with unsupported url, articleID: %d, src: %s", aid, src)
			}
			continue
		}

		rel, ok := downloaded[src]
		if !ok {
			name := uniqueImageName(imageFileName(src), src, usedNames)
			imageLocalFullPath := filepath.Join(imagesFolder, name)

			headers := make(map[string]string, 2)
			headers[geektime.Origin] = geektime.DefaultBaseURL
			headers[geektime.UserAgent] = geektime.DefaultUserAgent

			if _, err := downloader.DownloadFileConcurrently(ctx, imageLocalFullPath, src, headers, 1); err != nil {
				return fmt.Errorf("failed to download image %s: %w", src, err)
			}

			r, err := filepath.Rel(dir, imageLocalFullPath)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(r)
			downloaded[src] = rel
		}

		setAttribute(img, "src", rel)
	}
	return nil
}

// imageFileName derives a safe file name from an image url.
// The query/fragment has to be cut first: the last path segment of
// ".../abc.jpg?wh=2172x948" would otherwise be "abc.jpg?wh=2172x948", and a
// markdown title containing a slash ("... "C/S架构") would be taken as part of
// the path and produce an invalid windows file name.
func imageFileName(src string) string {
	name := src
	if i := strings.IndexAny(name, "?#"); i > 0 {
		name = name[:i]
	}
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	// Filenamify removes the windows forbidden characters, "#" and "%" are
	// dropped as well because they would break the markdown link
	name = strings.NewReplacer("#", "-", "%", "-").Replace(filenamify.Filenamify(name))
	if name == "" || name == "." || name == ".." {
		name = fmt.Sprintf("image-%x", md5.Sum([]byte(src)))
	}
	return name
}

// uniqueImageName keeps two different images from sharing one file name, the
// same image url with different size parameters has the same path segment.
func uniqueImageName(name, src string, used map[string]string) string {
	if owner, ok := used[name]; !ok || owner == src {
		used[name] = src
		return name
	}
	candidate := fmt.Sprintf("%x%s", md5.Sum([]byte(src)), path.Ext(name))
	used[candidate] = src
	return candidate
}

// isRemoteImage reports whether the url can be fetched by the downloader
func isRemoteImage(src string) bool {
	u, err := url.Parse(src)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https")
}

func setAttribute(n *html.Node, key, value string) {
	for i := range n.Attr {
		if n.Attr[i].Key == key {
			n.Attr[i].Val = value
			return
		}
	}
	n.Attr = append(n.Attr, html.Attribute{Key: key, Val: value})
}

func getDefaultConverter() *converter.Converter {
	converterOnce.Do(func() {
		conv = converter.NewConverter(
			converter.WithPlugins(
				base.NewBasePlugin(),
				commonmark.NewCommonmarkPlugin(),
				table.NewTablePlugin(
					// 极客时间文章的表格没有 <th>，首行是列标题，把它提升为表头
					table.WithHeaderPromotion(true),
					// 单元格内允许换行，转换为 <br />，避免整张表被跳过
					table.WithNewlineBehavior(table.NewlineBehaviorPreserve),
				),
			),
		)
		// table 插件遇到 <ul>/<ol> 等节点会放弃整张表，
		// 所以在预渲染阶段把表格单元格内的列表解包成普通段落
		conv.Register.PreRenderer(unwrapListsInTables, converter.PriorityEarly)
	})
	return conv
}

// unwrapListsInTables 在预渲染阶段把 <table> 内部的 <ul>/<ol> 及其 <li>
// 解包，只保留子节点。极客时间文章的表格单元格经常包含列表，
// 而 html-to-markdown 的 table 插件遇到列表会跳过整张表。
func unwrapListsInTables(ctx converter.Context, doc *html.Node) {
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if dom.NodeName(n) == "table" {
			unwrapListNodes(n)
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
}

// unwrapListNodes 遍历 table 子树，将 ul/ol/li 节点替换为其子节点
func unwrapListNodes(tableNode *html.Node) {
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		// 先收集 children，因为解包会修改链表
		var children []*html.Node
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			children = append(children, c)
		}
		for _, c := range children {
			walk(c)
		}
		name := dom.NodeName(n)
		if name == "ul" || name == "ol" || name == "li" {
			unwrapNode(n)
		}
	}
	for c := tableNode.FirstChild; c != nil; c = c.NextSibling {
		walk(c)
	}
}

// unwrapNode 把节点的所有子节点移到该节点的位置，然后移除该节点
func unwrapNode(n *html.Node) {
	parent := n.Parent
	if parent == nil {
		return
	}
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		n.RemoveChild(c)
		parent.InsertBefore(c, n)
		c = next
	}
	parent.RemoveChild(n)
}
