package main

/*
#include "abi.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/adeebahmad01/cliproxy-antigravity/internal/plugin"
	pluginv2 "github.com/adeebahmad01/cliproxy-antigravity/internal/pluginabi/v2"
)

const maxFrameSegments = 1 << 20
const maxFrameSegmentBytes = 512 << 20

type hostReplyFrame struct {
	kind     uint32
	meta     []byte
	segments [][]byte
}

var hostReplyFrames sync.Map
var hostTicketSeq atomic.Uint64
var v2HostCaller = &pluginv2.HostCaller{Invoke: invokeHostV2}

type cFrame struct {
	frame *C.cpa_frame_v2
	frees []unsafe.Pointer
}

func (f *cFrame) free() {
	if f == nil {
		return
	}
	for _, ptr := range f.frees {
		C.free(ptr)
	}
	f.frees = nil
	f.frame = nil
}

func buildFrame(kind uint32, meta []byte, segments [][]byte) (*cFrame, error) {
	mem := C.calloc(1, C.size_t(C.plugin_v2_frame_size()))
	if mem == nil {
		return nil, errors.New("allocate v2 frame")
	}
	cf := &cFrame{frame: (*C.cpa_frame_v2)(mem), frees: []unsafe.Pointer{mem}}
	cf.frame.size = C.uint32_t(C.plugin_v2_frame_size())
	cf.frame.kind = C.uint32_t(kind)
	cf.frame.flags = 0
	cf.frame.count = C.uint32_t(len(segments))
	if len(meta) > 0 {
		ptr := C.CBytes(meta)
		if ptr == nil {
			cf.free()
			return nil, errors.New("allocate v2 frame metadata")
		}
		cf.frees = append(cf.frees, ptr)
		cf.frame.metadata.ptr = (*C.uint8_t)(ptr)
		cf.frame.metadata.len = C.uint64_t(len(meta))
	}
	if len(segments) > 0 {
		arr := C.calloc(C.size_t(len(segments)), C.size_t(unsafe.Sizeof(C.cpa_view_v2{})))
		if arr == nil {
			cf.free()
			return nil, errors.New("allocate v2 frame segments")
		}
		cf.frees = append(cf.frees, arr)
		views := unsafe.Slice((*C.cpa_view_v2)(arr), len(segments))
		for i, seg := range segments {
			if len(seg) == 0 {
				continue
			}
			ptr := C.CBytes(seg)
			if ptr == nil {
				cf.free()
				return nil, errors.New("allocate v2 frame segment")
			}
			cf.frees = append(cf.frees, ptr)
			views[i].ptr = (*C.uint8_t)(ptr)
			views[i].len = C.uint64_t(len(seg))
		}
		cf.frame.segments = (*C.cpa_view_v2)(arr)
	}
	return cf, nil
}

func copyFrame(frame *C.cpa_frame_v2) (uint32, []byte, [][]byte, error) {
	if frame == nil {
		return 0, nil, nil, errors.New("nil v2 frame")
	}
	if frame.size < C.uint32_t(C.plugin_v2_frame_size()) {
		return 0, nil, nil, fmt.Errorf("invalid v2 frame size %d", uint32(frame.size))
	}
	meta, err := copyView(frame.metadata.ptr, frame.metadata.len)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("frame metadata: %w", err)
	}
	count := uint64(frame.count)
	if count > maxFrameSegments {
		return 0, nil, nil, fmt.Errorf("too many frame segments %d", count)
	}
	segments := make([][]byte, 0, int(count))
	if count > 0 {
		if frame.segments == nil {
			return 0, nil, nil, errors.New("missing frame segments")
		}
		views := unsafe.Slice((*C.cpa_view_v2)(unsafe.Pointer(frame.segments)), int(count))
		for i := range views {
			seg, err := copyView(views[i].ptr, views[i].len)
			if err != nil {
				return 0, nil, nil, fmt.Errorf("frame segment %d: %w", i, err)
			}
			segments = append(segments, seg)
		}
	}
	return uint32(frame.kind), meta, segments, nil
}

func copyView(ptr *C.uint8_t, n C.uint64_t) ([]byte, error) {
	if n == 0 {
		return nil, nil
	}
	if ptr == nil {
		return nil, errors.New("nil view pointer")
	}
	if uint64(n) > maxFrameSegmentBytes {
		return nil, fmt.Errorf("frame view too large: %d bytes", uint64(n))
	}
	out := make([]byte, int(n))
	copy(out, unsafe.Slice((*byte)(unsafe.Pointer(ptr)), int(n)))
	return out, nil
}

func sendReplyFrame(frame *pluginv2.Frame) int32 {
	if frame == nil {
		return 1
	}
	cf, err := buildFrame(frame.Kind, frame.Meta, frame.Segments)
	if err != nil {
		return 1
	}
	defer cf.free()
	return int32(C.plugin_v2_reply(cf.frame))
}

func encodeFailureFrame(err error) *pluginv2.Frame {
	fail, encErr := pluginv2.EncodeFailure(err)
	if encErr != nil {
		return nil
	}
	return fail
}

//export cliproxyPluginV2Call
func cliproxyPluginV2Call(instance C.uint64_t, method C.uint32_t, frame *C.cpa_frame_v2) C.int32_t {
	kind, meta, segments, err := copyFrame(frame)
	if err != nil {
		if rc := sendReplyFrame(encodeFailureFrame(err)); rc == 0 {
			return 0
		}
		return 1
	}
	if kind != pluginv2.Request {
		err = fmt.Errorf("unexpected request frame kind %d", kind)
		if rc := sendReplyFrame(encodeFailureFrame(err)); rc == 0 {
			return 0
		}
		return 1
	}
	result, err := pluginv2.HandlePluginRequest(uint32(method), &pluginv2.Frame{Kind: kind, Meta: meta, Segments: segments}, plugin.HandleMethod)
	if err != nil {
		result = encodeFailureFrame(err)
	}
	if rc := sendReplyFrame(result); rc != 0 {
		return 1
	}
	return 0
}

//export cliproxyPluginV2HostReply
func cliproxyPluginV2HostReply(ticket C.uint64_t, frame *C.cpa_frame_v2) C.int32_t {
	kind, meta, segments, err := copyFrame(frame)
	if err != nil {
		return 1
	}
	if _, loaded := hostReplyFrames.LoadOrStore(uint64(ticket), hostReplyFrame{kind: kind, meta: meta, segments: segments}); loaded {
		return 1
	}
	return 0
}

//export cliproxyPluginV2Shutdown
func cliproxyPluginV2Shutdown(instance C.uint64_t) {
	plugin.Shutdown()
}

func invokeHostV2(method uint32, meta []byte, segments [][]byte) (uint32, []byte, [][]byte, error) {
	ticket := hostTicketSeq.Add(1)
	cf, err := buildFrame(pluginv2.Request, meta, segments)
	if err != nil {
		return 0, nil, nil, err
	}
	defer cf.free()
	rc := int32(C.plugin_v2_invoke_host(C.uint32_t(method), cf.frame, C.uint64_t(ticket)))
	raw, ok := hostReplyFrames.LoadAndDelete(ticket)
	if !ok {
		if rc != 0 {
			return 0, nil, nil, fmt.Errorf("host v2 call rc=%d", rc)
		}
		// Void host methods return without a reply frame.
		return pluginv2.Success, nil, nil, nil
	}
	reply := raw.(hostReplyFrame)
	if rc != 0 {
		return 0, nil, nil, fmt.Errorf("host v2 call rc=%d", rc)
	}
	return reply.kind, reply.meta, reply.segments, nil
}
