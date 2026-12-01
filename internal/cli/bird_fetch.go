package cli

import (
	"archive/zip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// BIRD Mini-Dev sources (CC BY-SA 4.0). The SQLite version of Mini-Dev runs
// on the original BIRD dev databases, so only dev.zip is needed.
const (
	birdQuestionsURL = "https://huggingface.co/datasets/birdsql/bird_mini_dev/resolve/main/data/mini_dev_sqlite.jsonl?download=true"
	birdDevZipURL    = "https://bird-bench.oss-cn-beijing.aliyuncs.com/dev.zip"
)

func newBirdFetchCommand() *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use:   "bird-fetch",
		Short: "Download BIRD Mini-Dev (SQLite questions + dev databases, about 330 MB)",
		Long: `Downloads the BIRD Mini-Dev question file (Hugging Face) and the BIRD dev
databases (about 330 MB zipped, about 1.4 GB unzipped), then unzips them.
The data is licensed CC BY-SA 4.0 and is not stored in this repository.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			return fetchBird(dir)
		},
	}
	cmd.Flags().StringVar(&dir, "dir", filepath.Join("data", "bird"), "Folder to download into")
	return cmd
}

func fetchBird(dir string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	questions := filepath.Join(dir, "mini_dev_sqlite.jsonl")
	if err := downloadIfMissing(birdQuestionsURL, questions); err != nil {
		return err
	}

	dbRoot := filepath.Join(dir, "dev_databases")
	if n := countSQLite(dbRoot); n >= 11 {
		fmt.Printf("Databases already present: %s (%d databases)\n", dbRoot, n)
	} else {
		zipPath := filepath.Join(dir, "dev.zip")
		if err := downloadIfMissing(birdDevZipURL, zipPath); err != nil {
			return err
		}
		// dev.zip holds dev_*/dev_databases.zip; unzip that inner archive.
		inner, err := extractInnerZip(zipPath, "dev_databases.zip", dir)
		if err != nil {
			return err
		}
		fmt.Println("Unzipping databases (about 1.4 GB)...")
		if err := unzipTo(inner, dir); err != nil {
			return err
		}
		_ = os.Remove(inner)
		if n := countSQLite(dbRoot); n < 11 {
			return fmt.Errorf("expected 11 databases in %s, found %d", dbRoot, n)
		}
	}

	fmt.Printf("\nReady.\n  questions: %s\n  databases: %s\n\nRun:\n  sqllm bird-eval --questions %s --db-root %s --sample 60\n",
		questions, dbRoot, questions, dbRoot)
	return nil
}

func countSQLite(dbRoot string) int {
	matches, _ := filepath.Glob(filepath.Join(dbRoot, "*", "*.sqlite"))
	return len(matches)
}

func downloadIfMissing(url, dest string) error {
	if fi, err := os.Stat(dest); err == nil && fi.Size() > 0 {
		fmt.Printf("Already downloaded: %s\n", dest)
		return nil
	}
	fmt.Printf("Downloading %s\n", url)

	client := &http.Client{Timeout: 2 * time.Hour}
	resp, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %d", url, resp.StatusCode)
	}

	tmp := dest + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	pw := &progressWriter{total: resp.ContentLength, label: filepath.Base(dest)}
	_, copyErr := io.Copy(f, io.TeeReader(resp.Body, pw))
	closeErr := f.Close()
	fmt.Println()
	if copyErr != nil {
		return fmt.Errorf("download %s: %w", url, copyErr)
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp, dest)
}

type progressWriter struct {
	total, done int64
	lastPct     int64
	label       string
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.done += int64(len(b))
	if p.total > 0 {
		pct := p.done * 100 / p.total
		if pct >= p.lastPct+10 {
			p.lastPct = pct - pct%10
			fmt.Printf("  %s: %d%% of %.0f MB\n", p.label, p.lastPct, float64(p.total)/1e6)
		}
	}
	return len(b), nil
}

// extractInnerZip copies the first entry named `name` out of an archive.
func extractInnerZip(zipPath, name, destDir string) (string, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if filepath.Base(f.Name) != name {
			continue
		}
		out := filepath.Join(destDir, name)
		if err := writeZipEntry(f, out); err != nil {
			return "", err
		}
		return out, nil
	}
	return "", fmt.Errorf("%s not found inside %s", name, zipPath)
}

// unzipTo extracts every entry, refusing paths that escape destDir and
// skipping macOS metadata folders.
func unzipTo(zipPath, destDir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()

	root, err := filepath.Abs(destDir)
	if err != nil {
		return err
	}
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "__MACOSX/") {
			continue
		}
		target := filepath.Join(root, filepath.FromSlash(f.Name))
		if target != root && !strings.HasPrefix(target, root+string(os.PathSeparator)) {
			return fmt.Errorf("unsafe path in archive: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
			continue
		}
		if err := writeZipEntry(f, target); err != nil {
			return err
		}
	}
	return nil
}

func writeZipEntry(f *zip.File, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.Create(target)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, rc); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
