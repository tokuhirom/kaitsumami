// Command fakeserver stands in for every outside service (two podcasts, the
// AI API, the podcast directory and S3), so that kaitsumami can be tried
// without an API key. See README.md.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/tokuhirom/kaitsumami/internal/fakes"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8099", "address to listen on")
	seconds := flag.Int("seconds", 120, "length of the generated audio")
	flag.Parse()

	dir, err := os.MkdirTemp("", "fakeserver-")
	if err != nil {
		log.Fatal(err)
	}
	audio := filepath.Join(dir, "a.mp3")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", fmt.Sprintf("sine=duration=%d", *seconds), audio).CombinedOutput(); err != nil {
		log.Fatalf("ffmpeg: %v: %s", err, out)
	}

	host := "http://" + *listen
	day := func(n int) string { return time.Now().AddDate(0, 0, -n).UTC().Format(time.RFC1123Z) }
	dur := fmt.Sprint(*seconds)
	ja := fakes.FeedXML(host, "ひとり開発ラジオ", "ja", "個人開発のことを一人で話すポッドキャストです。", []fakes.Episode{
		{GUID: "j5", Title: "#5 フィードリーダーを作り直した", AudioPath: "/a.mp3?5", Date: day(1), Duration: dur, Notes: "<p>話したこと</p><ul><li>SQLite</li><li>VACUUM INTO</li></ul>"},
		{GUID: "j4", Title: "#4 夜通しハッカソンの記録", AudioPath: "/a.mp3?4", Date: day(8), Duration: "5:10:00", Notes: "長い回です。"},
		{GUID: "j3", Title: "#3 IME の辞書", AudioPath: "/a.mp3?3", Date: day(15), Duration: dur, Notes: ""},
		{GUID: "j2", Title: "#2 自宅サーバー", AudioPath: "/a.mp3?2", Date: day(22), Duration: dur, Notes: ""},
	})
	en := fakes.FeedXML(host, "Solo Hacker Notes", "en-us", "One engineer talking about side projects.", []fakes.Episode{
		{GUID: "e1", Title: "Ep. 1: Building a feed reader", AudioPath: "/a.mp3?e1", Date: day(2), Duration: dur, Notes: "Links: Go, SQLite, WAL"},
	})

	mux := http.NewServeMux()
	serveFeed := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(body))
		}
	}
	mux.HandleFunc("/ja.xml", serveFeed(ja))
	mux.HandleFunc("/en.xml", serveFeed(en))
	mux.HandleFunc("/a.mp3", func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, audio) })
	mux.HandleFunc("/search", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"results":[
 {"collectionName":"ひとり開発ラジオ","artistName":"Example","feedUrl":"%[1]s/ja.xml","trackCount":4,"primaryGenreName":"テクノロジー","releaseDate":"%[2]s"},
 {"collectionName":"Solo Hacker Notes","artistName":"Example","feedUrl":"%[1]s/en.xml","trackCount":1,"primaryGenreName":"テクノロジー","releaseDate":"%[2]s"},
 {"collectionName":"フィードのない番組","artistName":"Example","trackCount":10}]}`, host, time.Now().UTC().Format(time.RFC3339))
	})
	mux.Handle("/v1/", &fakes.AI{})
	s3 := &fakes.S3{Bucket: "kaitsumami-test"}
	mux.Handle("/kaitsumami-test/", s3)
	mux.Handle("/kaitsumami-test", s3)
	log.Printf("fake services on %s", host)
	log.Fatal(http.ListenAndServe(*listen, mux)) //nolint:gosec // a local test tool
}
