/*
Copyright 2016 The Kubernetes Authors All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package filelog

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"k8s.io/klog/v2"

	"k8s.io/node-problem-detector/pkg/systemlogmonitor/logwatchers/types"
	logtypes "k8s.io/node-problem-detector/pkg/systemlogmonitor/types"
	"k8s.io/node-problem-detector/pkg/util"
	"k8s.io/node-problem-detector/pkg/util/tomb"
)

type filelogWatcher struct {
	cfg        types.WatcherConfig
	reader     *bufio.Reader
	closer     io.Closer
	translator *translator
	logCh      chan *logtypes.Log
	startTime  time.Time
	tomb       *tomb.Tomb
}

// NewSyslogWatcherOrDie creates a new log watcher. The function panics
// when encounters an error.
func NewSyslogWatcherOrDie(cfg types.WatcherConfig) types.LogWatcher {
	uptime, err := util.GetUptimeDuration()
	if err != nil {
		klog.Fatalf("failed to get uptime: %v", err)
	}
	startTime, err := util.GetStartTime(time.Now(), uptime, cfg.Lookback, cfg.Delay)
	if err != nil {
		klog.Fatalf("failed to get start time: %v", err)
	}

	return &filelogWatcher{
		cfg:        cfg,
		translator: newTranslatorOrDie(cfg.PluginConfig),
		startTime:  startTime,
		tomb:       tomb.NewTomb(),
		// A capacity 1000 buffer should be enough
		logCh: make(chan *logtypes.Log, 1000),
	}
}

// Make sure NewSyslogWatcher is types.WatcherCreateFunc.
var _ types.WatcherCreateFunc = NewSyslogWatcherOrDie

// Watch starts the filelog watcher.
func (s *filelogWatcher) Watch() (<-chan *logtypes.Log, error) {
	limit := defaultMaxLineBytes
	if raw, ok := s.cfg.PluginConfig["maxLineBytes"]; ok {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("filelog maxLineBytes must be a positive integer, got %q", raw)
		}
		limit = n
	}
	r, err := getLogReader(s.cfg.LogPath)
	if err != nil {
		return nil, err
	}
	s.reader = bufio.NewReader(r)
	s.closer = r
	klog.Info("Start watching filelog")
	go s.watchLoop(limit)
	return s.logCh, nil
}

// Stop stops the filelog watcher.
func (s *filelogWatcher) Stop() {
	s.tomb.Stop()
}

// watchPollInterval is the interval filelog log watcher will
// poll for pod change after reading to the end.
const watchPollInterval = 500 * time.Millisecond

const defaultMaxLineBytes = 1 << 20

// lineBuffer retains partial records across EOF polls. Once oversized, a
// record must be discarded through its newline, even if the file grows later.
type lineBuffer struct {
	data        bytes.Buffer
	limit       int
	discard     bool
	nextWarning time.Time
}

func (b *lineBuffer) consume(fragment []byte, complete bool) (string, bool) {
	size := len(fragment)
	if complete {
		size-- // ReadSlice includes the delimiter.
	}
	if !b.discard && size > b.limit-b.data.Len() {
		b.data.Reset()
		b.discard = true
		if now := time.Now(); !now.Before(b.nextWarning) {
			klog.Warningf("Skipping filelog record larger than %d bytes", b.limit)
			b.nextWarning = now.Add(time.Minute)
		}
	}
	if b.discard {
		b.discard = !complete
		return "", false
	}
	b.data.Write(fragment)
	if !complete {
		return "", false
	}
	line := b.data.String()
	b.data.Reset()
	return line, true
}

// watchLoop is the main watch loop of filelog watcher.
func (s *filelogWatcher) watchLoop(limit int) {
	defer func() {
		if err := s.closer.Close(); err != nil {
			klog.Errorf("Failed to close log file: %v", err)
		}
		close(s.logCh)
		s.tomb.Done()
	}()
	buffer := lineBuffer{limit: limit}
	for {
		select {
		case <-s.tomb.Stopping():
			klog.Infof("Stop watching filelog")
			return
		default:
		}

		fragment, err := s.reader.ReadSlice('\n')
		if err != nil && err != io.EOF && err != bufio.ErrBufferFull {
			klog.Errorf("Exiting filelog watch with error: %v", err)
			return
		}
		line, ready := buffer.consume(fragment, err == nil)
		if err == io.EOF {
			time.Sleep(watchPollInterval)
			continue
		}
		if !ready {
			continue
		}
		if s.filterSkipList(line) {
			continue
		}
		log, err := s.translator.translate(strings.TrimSuffix(line, "\n"))
		if err != nil {
			klog.Warningf("Unable to parse line: %q, %v", line, err)
			continue
		}
		// Discard messages before start time.
		if log.Timestamp.Before(s.startTime) {
			klog.V(5).Infof("Throwing away msg %q before start time: %v < %v", log.Message, log.Timestamp, s.startTime)
			continue
		}
		s.logCh <- log
	}
}

func (s *filelogWatcher) filterSkipList(line string) bool {
	for _, skipItem := range s.cfg.SkipList {
		if strings.Contains(line, skipItem) {
			return true
		}
	}
	return false
}
