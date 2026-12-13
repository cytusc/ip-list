package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type taskCache struct {
	sync.Mutex
	cfg     settings
	expires time.Time
}

func (cache *taskCache) update(cfg settings, err error, now time.Time) {
	cache.Lock()
	defer cache.Unlock()
	if err != nil {
		if strings.HasPrefix(err.Error(), "HTTP 4") {
			cache.cfg = settings{}
		}
		return
	}
	cache.cfg = cfg
	cache.expires = now.Add(15 * time.Minute)
}

func (cache *taskCache) current(now time.Time) settings {
	cache.Lock()
	defer cache.Unlock()
	if now.Before(cache.expires) {
		return cache.cfg
	}
	return settings{}
}

type windowQueue struct {
	sync.Mutex
	legacy string
	dir    string
}

func (queue *windowQueue) append(results []result, cfg settings) error {
	queue.Lock()
	defer queue.Unlock()
	path := filepath.Join(queue.dir, "open.json")
	var batches []resultBatch
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &batches); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	for len(results) > 0 {
		next := newBatch(nil, cfg)
		last := len(batches) - 1
		if last < 0 || batches[last].Mode != next.Mode || batches[last].Port != next.Port || len(batches[last].Results) >= 5000 {
			batches = append(batches, next)
			last++
		}
		count := min(5000-len(batches[last].Results), len(results))
		batches[last].Results = append(batches[last].Results, results[:count]...)
		results = results[count:]
	}
	return writeBatches(path, batches)
}

func (queue *windowQueue) seal() error {
	queue.Lock()
	defer queue.Unlock()
	name := fmt.Sprintf("%020d.json", time.Now().UnixNano())
	err := os.Rename(filepath.Join(queue.dir, "open.json"), filepath.Join(queue.dir, name))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (queue *windowQueue) flush(client *http.Client, base, token string) error {
	firstErr := flushPending(queue.legacy, client, base, token, 0)
	files, err := os.ReadDir(queue.dir)
	if os.IsNotExist(err) {
		return firstErr
	}
	if err != nil {
		return err
	}
	for _, file := range files {
		if file.IsDir() || len(file.Name()) != 25 || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		path := filepath.Join(queue.dir, file.Name())
		info, err := file.Info()
		if err != nil {
			return err
		}
		if time.Since(info.ModTime()) > 24*time.Hour {
			log.Printf("清理超出服务端接收期限的窗口 %s", file.Name())
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		if firstErr != nil {
			continue
		}
		if firstErr = flushPending(path, client, base, token, 0); firstErr != nil {
			continue
		}
		log.Printf("已确认延迟窗口 %s", file.Name())
	}
	return firstErr
}

func (queue *windowQueue) run(client *http.Client, base, token string) {
	ready := make(chan struct{}, 1)
	ready <- struct{}{}
	go func() {
		for range ready {
			for {
				err := queue.flush(client, base, token)
				if err == nil {
					break
				}
				log.Printf("待补传窗口保留：%v", err)
				time.Sleep(15 * time.Second)
			}
		}
	}()
	for {
		time.Sleep(time.Minute)
		if err := queue.seal(); err != nil {
			log.Printf("延迟窗口封存失败：%v", err)
		}
		select {
		case ready <- struct{}{}:
		default:
		}
	}
}
