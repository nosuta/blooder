#ifndef GO_DART_BRIDGE_H_
#define GO_DART_BRIDGE_H_

#include "dart_api_dl.h"

// Cross-heap allocator contract:
// - Request containers are allocated by Dart and freed by Dart.
// - Response/push containers are allocated on the Go side (C.malloc /
//   C.CBytes in BytesToPointerAddress) and freed by Dart *through* this
//   function (exposed to Dart via the Go-exported `FreeBytesContainer`
//   symbol), so the C allocator that allocated them also frees them.
void Blooder_FreeBytesContainer(void *ptr);

int64_t PointerAddr(void *ptr);
bool GoDart_PostCObject(Dart_Port_DL port, Dart_CObject *obj);
bool GoDart_PostPointerAddress(Dart_Port_DL port, int64_t ptrAddr);
bool GoDart_CloseNativePort(Dart_Port_DL port);

// ---------------------------------------------------------------------------
// blooder extensions (NOT vendored blooder code; see AGENTS.md §6):
// job queue between the Dart platform thread (RPC enqueue) and the single
// Blood core thread running the supervisor (RunCore). The queue stores
// request snapshots (C malloc+memcpy of the Dart container); the
// supervisor is the sole consumer (peek/copy/pop).
typedef struct BlooderJobRecord
{
    uint8_t has;
    // 0 = RPC request job, 1 = handler-done job (wakes the supervisor
    // so it can join the task and post Done without waiting for the
    // next request or the watchdog timeout), 2 = background-loop
    // spawn job (bytes carry the spawn encoding; port unused).
    uint8_t kind;
    int64_t port;
    uint64_t len;
} BlooderJobRecord;

// Snapshots `payload` (BytesContainer*) into the queue; never blocks.
void Blooder_RpcEnqueue(int64_t port, const void *payload);
// Enqueues a handler-completion job for `port`; never blocks.
void Blooder_EnqueueDone(int64_t port);
// Snapshots `data` as a background-spawn job; never blocks.
void Blooder_EnqueueSpawn(const uint8_t *data, uint64_t size);
// Head-of-queue record; blocks up to timeout_ms (<0 = forever) for a job.
BlooderJobRecord Blooder_JobPeek(int64_t timeout_ms);
// Copies head job bytes into out (cap bytes); returns bytes copied (0 if none).
uint64_t Blooder_JobCopy(uint8_t *out, uint64_t cap);
// Frees the head job snapshot.
void Blooder_JobPop(void);
// pthread_once: spawns the core thread running Blood's RunCore export.
void Blooder_StartCore(void);
// C-heap container copy of data, for response/push posts; 0 on OOM.
int64_t Blooder_AllocContainer(const uint8_t *data, uint64_t len);

#endif