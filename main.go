package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/fatih/color"
	"github.com/hashicorp/go-retryablehttp"
	"github.com/schollz/progressbar/v3"
	"github.com/spf13/cobra"
)

var version = "v1.0.0"

var verbose bool

var banner = []string{
	" .--. .-----. .--.  .--. .-.   .-.",
	": ,. :`-. .-': .; :: .--': :   : :",
	": :: :  : :  :    :: :   : :   : :",
	": :; :  : :  : :: :: :__ : :__ : :",
	"`.__.'  :_;  :_;:_;`.__.':___.':_;",
}

const repoURL = "https://github.com/grant-h/OTACLI"

const apiURL = "https://otachecker.com/api/ota?id="

type condition struct {
	Build            []string `json:"build"`
	BuildIncremental string   `json:"buildIncremental"`
	Device           []string `json:"device"`
}

type OTA struct {
	Fingerprint string `json:"fingerprint"`
	Info        struct {
		ID          int    `json:"id"`
		URL         string `json:"url"`
		Title       string `json:"title"`
		Size        int64  `json:"size"`
		Incremental bool   `json:"incremental"`
		Metadata    struct {
			Type      string    `json:"type"`
			Wipe      bool      `json:"wipe"`
			Downgrade bool      `json:"downgrade"`
			Pre       condition `json:"precondition"`
			Post      condition `json:"postcondition"`
		} `json:"metadata"`
		FoundDevices []struct {
			Device    string `json:"device"`
			Marketing string `json:"marketing"`
		} `json:"found_devices"`
	} `json:"ota_info"`
}

func main() {
	var output string
	var yes bool
	download := &cobra.Command{
		Use:     "download <ota-id>",
		GroupID: "main",
		Short:   "Download an OTA from OTAChecker by ID",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid OTA ID %q", args[0])
			}
			cmd.SilenceUsage = true
			return run(id, output, yes)
		},
	}
	download.Flags().StringVarP(&output, "output", "o", "", "output directory or file path")
	download.Flags().BoolVarP(&yes, "yes", "y", false, "download without prompting")

	root := &cobra.Command{Use: "otacli", Short: "CLI for OTAChecker.com", Long: "CLI for OTAChecker.com\n" + repoURL, Version: version}
	root.PersistentFlags().BoolVarP(&verbose, "verbose", "v", false, "print requests and extra details")
	root.AddGroup(&cobra.Group{ID: "main", Title: "Commands:"}, &cobra.Group{ID: "other", Title: "Other Commands:"})
	root.SetCompletionCommandGroupID("other")
	root.SetHelpCommandGroupID("other")
	root.AddCommand(download)
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

func printBanner() {
	ota, cli := color.New(color.FgGreen), color.New(color.FgHiWhite)
	for i, line := range banner {
		fmt.Print(ota.Sprint(line[:19]) + cli.Sprint(line[19:]))
		if i == len(banner)-1 {
			fmt.Print(" " + version)
		}
		fmt.Println()
	}
	fmt.Println()
}

func run(id int, output string, yes bool) error {
	printBanner()
	ota, err := fetchOTA(id)
	if err != nil {
		return err
	}
	printSummary(ota)

	dest := filename(ota)
	if output != "" {
		if fi, err := os.Stat(output); err == nil && fi.IsDir() {
			dest = filepath.Join(output, dest)
		} else {
			dest = output
		}
	}
	debugf("OTA URL: %s", ota.Info.URL)
	fmt.Printf("Saving to %s\n", dest)
	if !yes && !confirm("Download?") {
		fmt.Println("Aborted")
		return nil
	}
	fmt.Println()
	return downloadFile(ota.Info.URL, dest, ota.Info.Size)
}

func confirm(prompt string) bool {
	fmt.Printf("%s [y/N] ", prompt)
	answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes"
}

var client = &retryablehttp.Client{
	HTTPClient:   &http.Client{},
	RetryWaitMin: 2 * time.Second,
	RetryWaitMax: 30 * time.Second,
	RetryMax:     5,
	CheckRetry: func(ctx context.Context, resp *http.Response, err error) (bool, error) {
		return err == nil && resp.StatusCode == http.StatusTooManyRequests, nil
	},
	Backoff: func(lo, hi time.Duration, attempt int, resp *http.Response) time.Duration {
		wait := min(max(retryablehttp.DefaultBackoff(lo, hi, attempt, resp), lo<<attempt), hi)
		fmt.Fprintf(os.Stderr, "Rate limited, retrying in %s (%d/5)\n", wait, attempt+1)
		return wait
	},
	ErrorHandler: retryablehttp.PassthroughErrorHandler,
	RequestLogHook: func(_ retryablehttp.Logger, req *http.Request, _ int) {
		debugf("> GET %s", req.URL)
		for k, v := range req.Header {
			debugf("> %s: %s", k, strings.Join(v, ", "))
		}
	},
	ResponseLogHook: func(_ retryablehttp.Logger, resp *http.Response) {
		debugf("< %s %s", resp.Proto, resp.Status)
		if resp.ContentLength >= 0 {
			debugf("< Content-Length: %d", resp.ContentLength)
		}
	},
}

func get(url string, header http.Header) (*http.Response, error) {
	req, err := retryablehttp.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", "otacli/"+version+" (+"+repoURL+")")
	return client.Do(req)
}

func debugf(format string, args ...any) {
	if verbose {
		color.New(color.Faint).Fprintf(os.Stderr, format+"\n", args...)
	}
}

func fetchOTA(id int) (*OTA, error) {
	resp, err := get(apiURL+strconv.Itoa(id), nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, fmt.Errorf("OTA %d not found", id)
	default:
		return nil, fmt.Errorf("API error: %s", resp.Status)
	}

	var ota OTA
	if err := json.NewDecoder(resp.Body).Decode(&ota); err != nil {
		return nil, fmt.Errorf("decoding API response: %w", err)
	}
	if ota.Info.URL == "" {
		return nil, fmt.Errorf("OTA %d has no download URL", id)
	}
	return &ota, nil
}

func printSummary(ota *OTA) {
	info := ota.Info
	kind := "Full"
	if info.Incremental {
		kind = "Incremental"
	}
	if info.Metadata.Type != "" {
		kind += " (" + info.Metadata.Type + ")"
	}

	var models, codenames []string
	for _, d := range info.FoundDevices {
		if d.Marketing != "" {
			models = append(models, d.Marketing)
		}
		codenames = append(codenames, d.Device)
	}
	if len(codenames) == 0 {
		codenames = info.Metadata.Post.Device
	}

	bold := color.New(color.Bold)
	fact := func(name, value string) {
		fmt.Printf("%s %s\n", bold.Sprintf("%-10s", name+":"), value)
	}
	warn := color.New(color.FgYellow).PrintlnFunc()

	fact(fmt.Sprintf("OTA %d", info.ID), info.Title)
	fact("Model", list(models))
	fact("Codename", list(codenames))
	fact("Type", kind)
	fact("Size", humanize.IBytes(uint64(info.Size)))
	if info.Metadata.Wipe {
		warn("⚠️  This OTA wipes the device")
	}
	if info.Metadata.Downgrade {
		warn("⚠️  This OTA downgrades the device")
	}
	bold.Println("Post-fingerprints:")
	for _, fp := range info.Metadata.Post.Build {
		fmt.Printf("  %s\n", fp)
	}
}

func list(items []string) string {
	if len(items) == 0 {
		return "unknown"
	}
	slices.Sort(items)
	return strings.Join(slices.Compact(items), ", ")
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// BRAND_DEVICE_FROM--TO_ota.zip, or BRAND_DEVICE_TO_ota.zip for full OTAs.
func filename(ota *OTA) string {
	parts := strings.Split(ota.Fingerprint, "/")
	to := ota.Info.Metadata.Post.BuildIncremental
	if len(parts) < 3 || to == "" {
		return path.Base(ota.Info.URL)
	}
	brand := parts[0]
	device, _, _ := strings.Cut(parts[2], ":")

	version := to
	if from := ota.Info.Metadata.Pre.BuildIncremental; ota.Info.Incremental && from != "" {
		version = from + "--" + to
	}
	return unsafeChars.ReplaceAllString(brand+"_"+device+"_"+version, "_") + "_ota.zip"
}

func downloadFile(url, dest string, size int64) error {
	var offset int64
	if fi, err := os.Stat(dest); err == nil {
		offset = fi.Size()
	}
	if size > 0 && offset == size {
		fmt.Println("Already downloaded")
		return nil
	}
	if size > 0 && offset > size {
		offset = 0
	}

	header := http.Header{}
	if offset > 0 {
		header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := get(url, header)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	flags := os.O_CREATE | os.O_WRONLY
	switch resp.StatusCode {
	case http.StatusPartialContent:
		flags |= os.O_APPEND
		fmt.Printf("Resuming at %s\n", humanize.IBytes(uint64(offset)))
	case http.StatusOK:
		flags |= os.O_TRUNC
		offset = 0
	default:
		return fmt.Errorf("download failed: %s", resp.Status)
	}

	f, err := os.OpenFile(dest, flags, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	if size <= 0 {
		size = offset + resp.ContentLength
	}
	bar := progressbar.DefaultBytes(size, "downloading")
	bar.Set64(offset)
	if _, err := io.Copy(io.MultiWriter(f, bar), resp.Body); err != nil {
		return err
	}

	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if size > 0 && fi.Size() != size {
		return fmt.Errorf("size mismatch: got %d bytes, expected %d", fi.Size(), size)
	}
	fmt.Println("Done")
	return nil
}
