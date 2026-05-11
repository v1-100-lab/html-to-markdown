package saveimages

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/JohannesKaufmann/dom"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"golang.org/x/net/html"
)

// Option is a function that configures the saveimages plugin.
type Option func(p *saveimagesPlugin)

// WithRoot sets the root directory for saving images.
func WithRoot(root string) Option {
	return func(p *saveimagesPlugin) {
		p.root = root
	}
}

// WithBase sets the base subdirectory for images (default: "_images").
func WithBase(base string) Option {
	return func(p *saveimagesPlugin) {
		p.base = base
	}
}

// WithExtensions sets the list of image extensions to process.
func WithExtensions(exts string) Option {
	return func(p *saveimagesPlugin) {
		p.extensions = parseExtensions(exts)
	}
}

// WithFlat enables flat mode (no path mirroring).
func WithFlat(flat bool) Option {
	return func(p *saveimagesPlugin) {
		p.flat = flat
	}
}

// WithURL sets the source URL of the HTML page being converted.
func WithURL(sourceURL string) Option {
	return func(p *saveimagesPlugin) {
		p.sourceURL = sourceURL
	}
}

// WithMarkdownPath sets the output path of the markdown file.
func WithMarkdownPath(markdownPath string) Option {
	return func(p *saveimagesPlugin) {
		p.markdownPath = markdownPath
	}
}

type saveimagesPlugin struct {
	root         string
	base         string
	extensions   []string
	flat         bool
	sourceURL    string
	markdownPath string

	// Internal state
	downloadedImages map[string]string // original URL -> relative path
	httpClient       *http.Client
}

// NewSaveimagesPlugin creates a new saveimages plugin.
func NewSaveimagesPlugin(opts ...Option) converter.Plugin {
	plugin := &saveimagesPlugin{
		root:             "",
		base:             "_images",
		extensions:       []string{"png", "jpg", "jpeg", "webp", "gif", "bmp"},
		flat:             false,
		sourceURL:        "",
		downloadedImages: make(map[string]string),
		httpClient:       &http.Client{},
	}

	for _, opt := range opts {
		opt(plugin)
	}

	return plugin
}

func (s *saveimagesPlugin) Name() string {
	return "saveimages"
}

func (s *saveimagesPlugin) Init(conv *converter.Converter) error {
	// Register PreRenderer to download images before rendering
	conv.Register.PreRenderer(s.handlePreRender, converter.PriorityStandard)

	// Register a renderer to output images with relative paths
	// Use PriorityEarly to ensure this runs before commonmark's renderer (PriorityStandard)
	conv.Register.Renderer(s.handleRender, converter.PriorityEarly)

	// Use PostRenderer as a fallback to replace any remaining URLs
	conv.Register.PostRenderer(s.handlePostRender, converter.PriorityStandard)

	return nil
}

// handleARender handles <a> tags that wrap images
func (s *saveimagesPlugin) handleARender(ctx converter.Context, w converter.Writer, node *html.Node) converter.RenderStatus {
	if dom.NodeName(node) != "a" {
		return converter.RenderTryNext
	}

	href := dom.GetAttributeOr(node, "href", "")
	if href == "" || !isImageURL(href) {
		return converter.RenderTryNext
	}

	// Check if this <a> wraps an <img> (might be nested in divs)
	// Use the same findAncestorAWithImageHref approach - check descendants
	var imgNode *html.Node
	var findImg func(n *html.Node) bool
	findImg = func(n *html.Node) bool {
		if dom.NodeName(n) == "img" {
			imgNode = n
			return true
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			if findImg(child) {
				return true
			}
		}
		return false
	}

	if !findImg(node) {
		return converter.RenderTryNext
	}

	if imgNode == nil {
		return converter.RenderTryNext
	}

	// Get the image src
	imgSrc := getImageSrc(imgNode)
	if imgSrc == "" {
		return converter.RenderTryNext
	}

	// Compute absolute URLs
	absImgSrc := ctx.AssembleAbsoluteURL(ctx, "img", imgSrc)
	absHref := ctx.AssembleAbsoluteURL(ctx, "a", href)

	// Ensure both are in downloadedImages (try to download if not)
	if _, exists := s.downloadedImages[absHref]; !exists {
		relPath, err := s.downloadImage(absHref)
		if err != nil {
			// Parent href failed - check if img src was downloaded
			if imgRelPath, exists := s.downloadedImages[absImgSrc]; exists {
				// Render just the image, no link
				alt := dom.GetAttributeOr(imgNode, "alt", "")
				w.WriteRune('!')
				w.WriteRune('[')
				w.WriteString(alt)
				w.WriteRune(']')
				w.WriteRune('(')
				w.WriteString(imgRelPath)
				w.WriteRune(')')
				return converter.RenderSuccess
			}
			return converter.RenderTryNext
		}
		s.downloadedImages[absHref] = relPath
	}

	// Check if img src was downloaded
	imgRelPath, imgExists := s.downloadedImages[absImgSrc]
	if !imgExists {
		// Img src not downloaded, just return try next
		return converter.RenderTryNext
	}

	// Both href and img src are downloaded
	// Render as linked image: [![alt](img-path)](href-path)
	alt := dom.GetAttributeOr(imgNode, "alt", "")

	hrefRelPath := s.downloadedImages[absHref]

	// If href points to different image than img src, use img path for the link too
	// to avoid broken links
	linkPath := hrefRelPath
	if absHref != absImgSrc {
		// Different images - use the img path for the link to avoid broken link
		linkPath = imgRelPath
	}

	// Render as linked image: [![alt](img-path)](link-path)
	w.WriteRune('!')
	w.WriteRune('[')
	w.WriteString(alt)
	w.WriteString("](")
	w.WriteString(imgRelPath)
	w.WriteRune(')')
	w.WriteString("](")
	w.WriteString(linkPath)
	w.WriteRune(')')

	return converter.RenderSuccess
}

// isIconURL checks if a URL is an icon file
func isIconURL(urlStr string) bool {
	lower := strings.ToLower(urlStr)
	iconNames := []string{"favicon", "apple-touch-icon", "apple-icon", "android-icon", "ms-icon", "manifest"}
	for _, name := range iconNames {
		if strings.Contains(lower, name) {
			return true
		}
	}
	return false
}

// getImageSrc extracts the image URL from an img node
func getImageSrc(node *html.Node) string {
	// Try spl-src first (common in this site's HTML)
	if src := dom.GetAttributeOr(node, "spl-src", ""); src != "" {
		return src
	}
	// Try src attribute
	if src := dom.GetAttributeOr(node, "src", ""); src != "" {
		return src
	}
	// Try data-zoom attribute
	return dom.GetAttributeOr(node, "data-zoom", "")
}

// collectImageURLs finds all unique images in the document
func (s *saveimagesPlugin) collectImageURLs(doc *html.Node) []string {
	urlMap := make(map[string]bool)

	var walker func(node *html.Node)
	walker = func(node *html.Node) {
		name := dom.NodeName(node)

		// Check for <img> tags
		if name == "img" {
			if src := getImageSrc(node); src != "" && isImageURL(src) && !isIconURL(src) {
				urlMap[src] = true
			}
		}

		// Check for <a> tags with image hrefs (only if no img child)
		if name == "a" {
			if href := dom.GetAttributeOr(node, "href", ""); href != "" && isImageURL(href) && !isIconURL(href) {
				if !hasImgChild(node) {
					urlMap[href] = true
				}
			}
		}

		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walker(child)
		}
	}

	walker(doc)

	urls := make([]string, 0, len(urlMap))
	for u := range urlMap {
		urls = append(urls, u)
	}
	return urls
}

func hasImgChild(node *html.Node) bool {
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if dom.NodeName(child) == "img" {
			return true
		}
	}
	return false
}

// findAncestorAWithImageHref finds the nearest ancestor <a> tag that has an image href
func findAncestorAWithImageHref(node *html.Node) *html.Node {
	for current := node.Parent; current != nil; current = current.Parent {
		if dom.NodeName(current) == "a" {
			href := dom.GetAttributeOr(current, "href", "")
			if href != "" && isImageURL(href) {
				return current
			}
		}
	}
	return nil
}

// handlePreRender collects and downloads all images
func (s *saveimagesPlugin) handlePreRender(ctx converter.Context, doc *html.Node) {
	if s.root == "" || s.sourceURL == "" {
		return
	}

	// Collect image URLs
	imageURLs := s.collectImageURLs(doc)

	// Download each image
	for _, imageURL := range imageURLs {
		if _, exists := s.downloadedImages[imageURL]; !exists {
			relPath, err := s.downloadImage(imageURL)
			if err != nil {
				fmt.Printf("Warning: failed to download image %s: %v\n", imageURL, err)
				continue
			}
			s.downloadedImages[imageURL] = relPath
		}
	}
}

// handleRender outputs img tags with relative paths
func (s *saveimagesPlugin) handleRender(ctx converter.Context, w converter.Writer, node *html.Node) converter.RenderStatus {
	if dom.NodeName(node) != "img" {
		return converter.RenderTryNext
	}

	src := getImageSrc(node)
	if src == "" {
		return converter.RenderTryNext
	}

	// Check if there's an ancestor <a> tag that also points to an image
	// (the <img> might be nested inside divs inside the <a>)
	// If so, try to handle it properly - download both URLs if needed
	// and render appropriately to avoid broken links.
	ancestorA := findAncestorAWithImageHref(node)
	if ancestorA != nil {
		parentHref := dom.GetAttributeOr(ancestorA, "href", "")
		if parentHref != "" {
			// Compute absolute URL for img src
			absSrc := ctx.AssembleAbsoluteURL(ctx, "img", src)
			absParentHref := ctx.AssembleAbsoluteURL(ctx, "a", parentHref)

			// Check if both parent href and img src are downloaded
			imgRelPath, imgExists := s.downloadedImages[absSrc]
			_, hrefExists := s.downloadedImages[absParentHref]

			if imgExists {
				alt := dom.GetAttributeOr(node, "alt", "")

				// Render the image with relative path
				// If parent href is different from img src, we need to decide whether to add a link
				// - If parent href was downloaded (exists in downloadedImages), use its relative path
				// - If parent href failed (not in downloadedImages), use img's relative path to avoid broken link
				// - If they're the same, no need for separate link
				w.WriteRune('!')
				w.WriteRune('[')
				w.WriteString(alt)
				w.WriteRune(']')
				w.WriteRune('(')
				w.WriteString(imgRelPath)
				w.WriteRune(')')

				// Add a link around the image if appropriate
				if absParentHref != absSrc {
					// Parent href is different from img src
					linkPath := ""
					if hrefExists {
						// Parent href was downloaded - use its relative path
						linkPath = s.downloadedImages[absParentHref]
					} else {
						// Parent href failed - use img's relative path to avoid broken link
						linkPath = imgRelPath
					}
					w.WriteString("](")
					w.WriteString(linkPath)
					w.WriteRune(')')
				}

				return converter.RenderSuccess
			}
		}
	}

	// Convert to absolute URL
	absSrc := ctx.AssembleAbsoluteURL(ctx, "img", src)

	// Look up the relative path
	relPath, exists := s.downloadedImages[absSrc]
	if !exists {
		relPath = src
	}

	// Build markdown image
	alt := dom.GetAttributeOr(node, "alt", "")
	w.WriteRune('!')
	w.WriteRune('[')
	w.WriteString(alt)
	w.WriteRune(']')
	w.WriteRune('(')
	w.WriteString(relPath)
	w.WriteRune(')')

	return converter.RenderSuccess
}

// handlePostRender replaces any remaining absolute URLs with relative paths
func (s *saveimagesPlugin) handlePostRender(ctx converter.Context, markdown []byte) []byte {
	if len(s.downloadedImages) == 0 {
		return markdown
	}

	result := string(markdown)

	// Replace all downloaded image URLs with relative paths
	for absURL, relPath := range s.downloadedImages {
		// Escape special regex characters in URL for proper replacement
		escapedURL := escapeForReplace(absURL)

		// Replace in image syntax: ![alt](absURL) -> ![alt](relPath)
		result = strings.Replace(result, "![]("+absURL+")", "![]("+relPath+")", -1)
		// Replace in link syntax: [text](absURL) -> [text](relPath)
		// This handles both ![alt](absURL) -> ![alt](relPath) and [text](absURL) -> [text](relPath)
		result = strings.Replace(result, "]("+escapedURL+")", "]("+relPath+")", -1)
		// Also handle the case where image was converted as ![alt](absURL) with alt text
		// Match ![any alt text](absURL)
		result = replaceImageWithAlt(result, absURL, relPath)
	}

	return []byte(result)
}

// escapeForReplace escapes special characters in URL for string replacement
func escapeForReplace(s string) string {
	return strings.NewReplacer(
		"(", "\\(",
		")", "\\)",
		".", "\\.",
		"+", "\\+",
		"*", "\\*",
		"?", "\\?",
		"[", "\\[",
		"]", "\\]",
	).Replace(s)
}

// replaceImageWithAlt replaces ![alt](url) patterns
func replaceImageWithAlt(markdown, oldURL, newPath string) string {
	// Match ![anything](oldURL) pattern
	// We need to find ![...](oldURL) and replace with ![...](newPath)
	var result strings.Builder
	remaining := markdown

	for {
		idx := strings.Index(remaining, "![")
		if idx == -1 {
			result.WriteString(remaining)
			break
		}

		// Write everything up to ![
		result.WriteString(remaining[:idx])
		remaining = remaining[idx:]

		// Find the closing ](
		linkIdx := strings.Index(remaining, "]("+oldURL+")")
		if linkIdx != -1 {
			// Found a match: ![...](oldURL)
			// Write the image prefix up to ](oldURL)
			result.WriteString(remaining[:linkIdx+2]) // ![alttext]( -> includes ](
			result.WriteString(newPath)
			result.WriteString(")")
			remaining = remaining[linkIdx+len("]("+oldURL+")"):]
		} else {
			// Not a match, just write the ![
			result.WriteString("![")
			remaining = remaining[2:]
		}
	}

	return result.String()
}

// downloadImage downloads an image and returns its relative path
func (s *saveimagesPlugin) downloadImage(imageURL string) (string, error) {
	absURL, err := s.makeAbsoluteURL(imageURL)
	if err != nil {
		return "", fmt.Errorf("failed to parse URL: %w", err)
	}

	destPath, err := s.getDestinationPath(absURL)
	if err != nil {
		return "", fmt.Errorf("failed to get destination path: %w", err)
	}

	// Check if already exists
	if _, err := os.Stat(destPath); err == nil {
		return s.getRelativePath(destPath), nil
	}

	// Create directory
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("failed to create directory: %w", err)
	}

	// Download
	resp, err := s.httpClient.Get(absURL)
	if err != nil {
		return "", fmt.Errorf("failed to download: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	// Save to file
	file, err := os.Create(destPath)
	if err != nil {
		return "", fmt.Errorf("failed to create file: %w", err)
	}
	defer file.Close()

	_, err = io.Copy(file, resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to write file: %w", err)
	}

	return s.getRelativePath(destPath), nil
}

func (s *saveimagesPlugin) makeAbsoluteURL(imageURL string) (string, error) {
	base, err := url.Parse(s.sourceURL)
	if err != nil {
		return "", err
	}
	rel, err := url.Parse(imageURL)
	if err != nil {
		return "", err
	}
	return base.ResolveReference(rel).String(), nil
}

func (s *saveimagesPlugin) getDestinationPath(imageURL string) (string, error) {
	parsed, err := url.Parse(imageURL)
	if err != nil {
		return "", err
	}

	hostSlug := slugify(parsed.Host)
	imgPath := strings.TrimLeft(parsed.Path, "/")
	imgPath = strings.Split(imgPath, "?")[0]
	filename := filepath.Base(imgPath)
	if filename == "" || filename == "." {
		filename = "image"
	}
	dirPath := filepath.Dir(imgPath)
	if dirPath == "." {
		dirPath = ""
	}

	var finalPath string
	if s.flat {
		pathSlug := slugifyPath(dirPath)
		if pathSlug != "" {
			finalPath = filepath.Join(hostSlug, pathSlug, filename)
		} else {
			finalPath = filepath.Join(hostSlug, filename)
		}
	} else {
		finalPath = filepath.Join(hostSlug, dirPath, filename)
		finalPath = strings.ReplaceAll(finalPath, "/", string(filepath.Separator))
	}

	return filepath.Join(s.root, s.base, finalPath), nil
}

func (s *saveimagesPlugin) getRelativePath(fullImagePath string) string {
	if s.markdownPath == "" {
		return fullImagePath
	}
	relPath, err := filepath.Rel(filepath.Dir(s.markdownPath), fullImagePath)
	if err != nil {
		return fullImagePath
	}
	return relPath
}

func isImageURL(urlStr string) bool {
	if strings.HasPrefix(urlStr, "data:") {
		return false
	}
	u, err := url.Parse(urlStr)
	if err != nil {
		return false
	}
	ext := strings.ToLower(filepath.Ext(u.Path))
	ext = strings.TrimPrefix(ext, ".")
	for _, e := range defaultExtensions {
		if ext == e {
			return true
		}
	}
	return false
}

func slugify(s string) string {
	if s == "" {
		return s
	}
	var result strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			result.WriteRune(r)
		} else if r == '-' || r == '_' {
			result.WriteRune('-')
		} else if r == '.' {
			result.WriteRune('-')
		} else {
			result.WriteRune('-')
		}
	}
	resultStr := strings.Trim(result.String(), "-")
	for strings.Contains(resultStr, "--") {
		resultStr = strings.ReplaceAll(resultStr, "--", "-")
	}
	return resultStr
}

func slugifyPath(p string) string {
	p = strings.ReplaceAll(p, "/", "-")
	p = strings.ReplaceAll(p, string(filepath.Separator), "-")
	return slugify(p)
}

func parseExtensions(exts string) []string {
	parts := strings.Split(exts, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		p = strings.TrimPrefix(p, ".")
		if p != "" {
			result = append(result, strings.ToLower(p))
		}
	}
	if len(result) == 0 {
		return defaultExtensions
	}
	return result
}

var defaultExtensions = []string{"png", "jpg", "jpeg", "webp", "gif", "bmp"}
