//go:build ignore

// Standalone disk load for project_wal_disk.py. No server imports or live data.
package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	n, err := strconv.Atoi(os.Args[1])
	if err != nil || n < 1 || n > 64 {
		panic("expected 1..64 writers")
	}
	var ready, done sync.WaitGroup
	ready.Add(n)
	done.Add(n)
	start, stop := make(chan struct{}), make(chan struct{})
	times := make([][]int64, n)
	for i := range n {
		go func() {
			defer done.Done()
			f, err := os.CreateTemp(".", "sync-*")
			check(err)
			defer os.Remove(f.Name())
			defer f.Close()
			var block [4096]byte
			// Limit disk space to 1 MiB per writer, varying every block.
			write := func(k int) {
				binary.LittleEndian.PutUint64(block[:], uint64(k))
				_, err := f.WriteAt(block[:], int64(k%256)*4096)
				check(err)
				check(f.Sync())
			}
			write(0)
			ready.Done()
			<-start
			for k := 1; ; k++ {
				select {
				case <-stop:
					return
				default:
				}
				t := time.Now()
				write(k)
				times[i] = append(times[i], time.Since(t).Nanoseconds())
			}
		}()
	}
	ready.Wait()
	begin := time.Now()
	close(start)
	fmt.Println("ready")
	// EOF on parent exit also releases the workers.
	bufio.NewReader(os.Stdin).ReadByte()
	close(stop)
	done.Wait()
	elapsed := time.Since(begin).Seconds()
	var all []int64
	for _, row := range times {
		if len(row) == 0 {
			panic("inactive writer")
		}
		all = append(all, row...)
	}
	slices.Sort(all)
	ms := func(p int) float64 { return float64(all[(len(all)-1)*p/100]) / 1e6 }
	check(json.NewEncoder(os.Stdout).Encode(map[string]any{
		"workers": n, "seconds": elapsed, "ops": len(all), "ops_s": float64(len(all)) / elapsed,
		"p50_ms": ms(50), "p95_ms": ms(95), "p99_ms": ms(99),
	}))
}
