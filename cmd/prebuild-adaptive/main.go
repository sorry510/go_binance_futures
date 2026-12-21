// Command prebuild-adaptive indexes verified local daily trade archives.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"time"

	hm "go_binance_futures/service/historicalmarket"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	dir := flag.String("cache", "", "已校验的本地逐笔 ZIP 所在目录")
	symbol := flag.String("symbol", "", "USDT-M 交易对")
	from := flag.String("from", "", "UTC 起始日期 YYYY-MM-DD")
	to := flag.String("to", "", "UTC 结束日期 YYYY-MM-DD（含），默认与起始日相同")
	flag.Parse()
	if *dir == "" || *symbol == "" || *from == "" || flag.NArg() != 0 {
		return fmt.Errorf("请指定 -cache、-symbol 和 -from，可选 -to")
	}
	if *to == "" {
		*to = *from
	}
	start, e1 := time.Parse(time.DateOnly, *from)
	end, e2 := time.Parse(time.DateOnly, *to)
	if e1 != nil || e2 != nil || end.Before(start) {
		return fmt.Errorf("日期范围无效，请使用 YYYY-MM-DD")
	}
	if info, err := os.Stat(*dir); err != nil || !info.IsDir() {
		return fmt.Errorf("本地归档目录不存在或不可读")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	// A standalone preparation job never evicts the user's existing archives.
	client, err := hm.NewPublicDataClient(hm.PublicDataClientConfig{CacheDir: *dir})
	if err != nil {
		return err
	}
	defer client.Close()
	client.SetReplayEnd(end.UnixMilli())
	for date := start; !date.After(end); date = date.AddDate(0, 0, 1) {
		begin := time.Now()
		stats, err := client.PrebuildTradeDay(ctx, *symbol, date)
		fmt.Printf("%s %s 新建 %d 分钟，复用 %d 分钟，空分钟 %d，耗时 %s\n", *symbol, date.Format(time.DateOnly), stats.Built, stats.Reused, stats.Empty, time.Since(begin))
		if err != nil {
			return err
		}
	}
	return nil
}
