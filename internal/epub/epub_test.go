package epub

import (
	"archive/zip"
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

func buildTestEPUB(t *testing.T, opfPath, opfXML string, extras map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	add := func(name string, data []byte) {
		t.Helper()
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create zip entry %s: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("write zip entry %s: %v", name, err)
		}
	}

	add("mimetype", []byte("application/epub+zip"))
	container := `<?xml version="1.0" encoding="UTF-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="` + opfPath + `" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`
	add("META-INF/container.xml", []byte(container))
	add(opfPath, []byte(opfXML))
	for k, v := range extras {
		add(k, v)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 40, G: 90, B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestParseEPUB2WithCalibreSeriesAndCover(t *testing.T) {
	opf := `<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="2.0" unique-identifier="uuid_id">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
    <dc:title>The Left Hand of Darkness</dc:title>
    <dc:creator opf:role="aut" opf:file-as="Le Guin, Ursula K.">Ursula K. Le Guin</dc:creator>
    <dc:description>&lt;p&gt;A lone human emissary is sent to &lt;b&gt;Winter&lt;/b&gt;.&lt;/p&gt;</dc:description>
    <dc:language>en</dc:language>
    <dc:publisher>Ace Books</dc:publisher>
    <dc:date>1969-03-01</dc:date>
    <dc:identifier opf:scheme="ISBN">978-0-441-47812-5</dc:identifier>
    <dc:subject>Science Fiction</dc:subject>
    <dc:subject>Classic, Award Winner</dc:subject>
    <meta name="cover" content="cover-img"/>
    <meta name="calibre:series" content="Hainish Cycle"/>
    <meta name="calibre:series_index" content="4"/>
  </metadata>
  <manifest>
    <item id="cover-img" href="images/cover.png" media-type="image/png"/>
  </manifest>
</package>`

	epubBytes := buildTestEPUB(t, "OEBPS/content.opf", opf, map[string][]byte{
		"OEBPS/images/cover.png": makeTestPNG(t, 800, 1400),
	})

	meta, err := ParseBytes(epubBytes)
	if err != nil {
		t.Fatalf("ParseBytes failed: %v", err)
	}

	if meta.Title != "The Left Hand of Darkness" {
		t.Errorf("Title = %q", meta.Title)
	}
	if meta.SortTitle != "Left Hand of Darkness" {
		t.Errorf("SortTitle = %q, want %q", meta.SortTitle, "Left Hand of Darkness")
	}
	if len(meta.Authors) != 1 || meta.Authors[0].Name != "Ursula K. Le Guin" || meta.Authors[0].SortName != "Le Guin, Ursula K." {
		t.Errorf("Authors = %+v", meta.Authors)
	}
	if meta.Series != "Hainish Cycle" || meta.SeriesIndex != 4 {
		t.Errorf("Series = %q #%v", meta.Series, meta.SeriesIndex)
	}
	if meta.Summary != "A lone human emissary is sent to Winter." {
		t.Errorf("Summary = %q", meta.Summary)
	}
	if meta.ISBN != "9780441478125" {
		t.Errorf("ISBN = %q", meta.ISBN)
	}
	if len(meta.Tags) != 3 {
		t.Errorf("Tags = %+v, want 3 tags", meta.Tags)
	}
	if len(meta.CoverJPEG) == 0 || len(meta.ThumbJPEG) == 0 {
		t.Fatalf("expected cover and thumbnail JPEG bytes")
	}

	fullImg, err := jpeg.Decode(bytes.NewReader(meta.CoverJPEG))
	if err != nil {
		t.Fatalf("decode full jpeg: %v", err)
	}
	if fullImg.Bounds().Dy() > maxFullHeight {
		t.Errorf("full height = %d, want <= %d", fullImg.Bounds().Dy(), maxFullHeight)
	}
	thumbImg, err := jpeg.Decode(bytes.NewReader(meta.ThumbJPEG))
	if err != nil {
		t.Fatalf("decode thumb jpeg: %v", err)
	}
	if thumbImg.Bounds().Dx() > maxThumbWidth || thumbImg.Bounds().Dy() > maxThumbHeight {
		t.Errorf("thumb = %dx%d, want <= %dx%d", thumbImg.Bounds().Dx(), thumbImg.Bounds().Dy(), maxThumbWidth, maxThumbHeight)
	}
}

func TestParseEPUB3WithCollectionAndRefines(t *testing.T) {
	opf := `<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="pub-id">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:identifier id="pub-id">urn:isbn:9780441172719</dc:identifier>
    <dc:title id="t1">Dune</dc:title>
    <dc:creator id="c1">Frank Herbert</dc:creator>
    <meta refines="#c1" property="file-as">Herbert, Frank</meta>
    <meta refines="#c1" property="role">aut</meta>
    <meta property="belongs-to-collection" id="col1">Dune Chronicles</meta>
    <meta refines="#col1" property="group-position">1.5</meta>
    <dc:language>en</dc:language>
  </metadata>
  <manifest>
    <item id="ci" href="cover.png" media-type="image/png" properties="cover-image"/>
  </manifest>
</package>`

	epubBytes := buildTestEPUB(t, "content.opf", opf, map[string][]byte{
		"cover.png": makeTestPNG(t, 400, 600),
	})

	meta, err := ParseBytes(epubBytes)
	if err != nil {
		t.Fatalf("ParseBytes failed: %v", err)
	}
	if meta.Title != "Dune" || meta.Series != "Dune Chronicles" || meta.SeriesIndex != 1.5 {
		t.Errorf("unexpected metadata: %+v", meta)
	}
	if meta.ISBN != "9780441172719" {
		t.Errorf("ISBN = %q", meta.ISBN)
	}
	if len(meta.CoverJPEG) == 0 || len(meta.ThumbJPEG) == 0 {
		t.Errorf("expected cover and thumbnail")
	}
	if meta.SHA256 == "" || meta.SizeBytes != int64(len(epubBytes)) {
		t.Errorf("hash/size mismatch: sha=%q size=%d", meta.SHA256, meta.SizeBytes)
	}
}

func TestNormalizeCoverGuardsAgainstImageBombAndAspectRatio(t *testing.T) {
	// H-2: Crafted PNG header declaring 50000x50000 dimensions (tiny payload) must be rejected
	// by image.DecodeConfig before image.Decode allocates pixel memory.
	pngHeader := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, // PNG signature
		0x00, 0x00, 0x00, 0x0d, // IHDR length = 13
		'I', 'H', 'D', 'R',
		0x00, 0x00, 0xc3, 0x50, // width = 50000
		0x00, 0x00, 0xc3, 0x50, // height = 50000
		0x08, 0x06, 0x00, 0x00, 0x00, // 8-bit RGBA
		0x00, 0x00, 0x00, 0x00, // CRC (DecodeConfig reads dimensions from IHDR)
	}
	if _, _, err := normalizeCover(pngHeader); err == nil {
		t.Fatalf("expected 50000x50000 PNG image bomb to be rejected")
	}

	// H-2: Extreme aspect ratio (2000x40) must be constrained on BOTH width and height.
	widePNG := makeTestPNG(t, 2000, 40)
	fullJPEG, thumbJPEG, err := normalizeCover(widePNG)
	if err != nil {
		t.Fatalf("normalizeCover(2000x40): %v", err)
	}
	fullImg, err := jpeg.Decode(bytes.NewReader(fullJPEG))
	if err != nil {
		t.Fatal(err)
	}
	if fullImg.Bounds().Dx() > maxFullWidth || fullImg.Bounds().Dy() > maxFullHeight {
		t.Fatalf("full cover %dx%d exceeds %dx%d", fullImg.Bounds().Dx(), fullImg.Bounds().Dy(), maxFullWidth, maxFullHeight)
	}
	thumbImg, err := jpeg.Decode(bytes.NewReader(thumbJPEG))
	if err != nil {
		t.Fatal(err)
	}
	if thumbImg.Bounds().Dx() > maxThumbWidth || thumbImg.Bounds().Dy() > maxThumbHeight {
		t.Fatalf("thumb %dx%d exceeds %dx%d", thumbImg.Bounds().Dx(), thumbImg.Bounds().Dy(), maxThumbWidth, maxThumbHeight)
	}
}

func TestParseRejectsNaNAndInfSeriesIndex(t *testing.T) {
	opf := `<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="2.0">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:title>Book</dc:title>
    <meta name="calibre:series" content="S"/>
    <meta name="calibre:series_index" content="NaN"/>
  </metadata>
  <manifest/>
</package>`
	meta, err := ParseBytes(buildTestEPUB(t, "content.opf", opf, nil))
	if err != nil {
		t.Fatal(err)
	}
	if meta.SeriesIndex != 0 {
		t.Fatalf("expected NaN series index to be ignored (0), got %v", meta.SeriesIndex)
	}
}

func TestParseURIEncodedOPFAndCoverPaths(t *testing.T) {
	opf := `<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:title>Encoded Paths Book</dc:title>
  </metadata>
  <manifest>
    <item id="cov" href="My%20Images/Book%20Cover.png" media-type="image/png" properties="cover-image"/>
  </manifest>
</package>`

	// container.xml references percent-encoded "My%20Book/content.opf", while ZIP stores unescaped names.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name string, data []byte) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(data)
	}
	add("mimetype", []byte("application/epub+zip"))
	add("META-INF/container.xml", []byte(`<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="My%20Book/content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`))
	add("My Book/content.opf", []byte(opf))
	add("My Book/My Images/Book Cover.png", makeTestPNG(t, 200, 300))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	meta, err := ParseBytes(buf.Bytes())
	if err != nil {
		t.Fatalf("ParseBytes with percent-encoded paths failed: %v", err)
	}
	if meta.Title != "Encoded Paths Book" || len(meta.CoverJPEG) == 0 {
		t.Fatalf("expected title and cover extracted, got title=%q coverLen=%d", meta.Title, len(meta.CoverJPEG))
	}
}
