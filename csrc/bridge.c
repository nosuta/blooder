// Native-only (blooder Phase 5): the C shim owns pthreads and the
// job queue, which do not exist on wasm32-unknown-unknown. On wasm
// this file is empty; the Blooder_*/GoDart_* symbols stay undefined
// at link (--allow-undefined) and become JS-import stubs the worker
// host fills but never calls (web dispatch goes through host_post).
#ifndef __wasm32__

#include <stdlib.h>
#include <stdint.h>
#include <stdio.h>
#include "dart_api_dl.h"
#include "bridge.h"

// Mirror of the bytesContainer struct declared in the cgo preambles
// (dart_api/bridge.go and the generated go/main.go). Layout on 64-bit
// targets: message at offset 0, size at offset 8.
typedef struct bytesContainer
{
    void *message;
    int size;
} BytesContainer;

void Blooder_FreeBytesContainer(void *ptr)
{
    if (ptr == NULL)
    {
        return;
    }
    BytesContainer *bc = (BytesContainer *)ptr;
    if (bc->message != NULL)
    {
        free(bc->message);
        bc->message = NULL;
    }
    free(bc);
}

int64_t PointerAddr(void *ptr)
{
    int64_t p = (int64_t)ptr;
    return p;
}

bool GoDart_PostCObject(Dart_Port_DL port, Dart_CObject *obj)
{
    return Dart_PostCObject_DL(port, obj);
}

bool GoDart_PostPointerAddress(Dart_Port_DL port, int64_t ptrAddr)
{
    Dart_CObject dartObj;
    dartObj.type = Dart_CObject_kInt64;

    dartObj.value.as_int64 = ptrAddr;

    return Dart_PostCObject_DL(port, &dartObj);
}

bool GoDart_CloseNativePort(Dart_Port_DL port)
{
    return Dart_CloseNativePort_DL(port);
}

// ---------------------------------------------------------------------------
// blooder extensions (NOT vendored blooder code; see AGENTS.md §6): the job
// queue and core thread. Everything below is blooder's own addition; the
// vendored blooder glue above ends at GoDart_CloseNativePort.
#include <pthread.h>
#include <string.h>
#include <time.h>

// Blood runtime embedding entry points (declared in the generated
// header). Weak fallback definitions: cdylib/staticlib builds provide
// strong definitions from the Blood runtime which override these; exe
// and test links have no runtime embedding symbols, so the fallbacks
// apply — there the thread is already a Blood runtime thread, so
// enter/leave are no-ops and the trap code reads 0.
__attribute__((weak)) int32_t blood_thread_enter(void) { return 0; }
__attribute__((weak)) void blood_thread_leave(void) {}
__attribute__((weak)) int32_t blood_last_trap_code(void) { return 0; }
// Blood supervisor entry (shim-internal @export in main.blood), always
// defined by this package.
extern void RunCore(void);

typedef struct BlooderJob
{
    int64_t port;
    uint8_t kind;
    uint8_t *data;
    uint64_t len;
    struct BlooderJob *next;
} BlooderJob;

static BlooderJob *blooder_head = NULL;
static BlooderJob *blooder_tail = NULL;
static pthread_mutex_t blooder_mu = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t blooder_cv = PTHREAD_COND_INITIALIZER;

void Blooder_RpcEnqueue(int64_t port, const void *payload)
{
    const BytesContainer *bc = (const BytesContainer *)payload;
    if (bc == NULL || bc->size < 0)
    {
        return;
    }
    BlooderJob *job = (BlooderJob *)malloc(sizeof(BlooderJob));
    if (job == NULL)
    {
        return;
    }
    job->port = port;
    job->kind = 0;
    job->len = (uint64_t)bc->size;
    job->data = (uint8_t *)malloc(job->len ? job->len : 1);
    if (job->data == NULL)
    {
        free(job);
        return;
    }
    if (job->len > 0 && bc->message != NULL)
    {
        memcpy(job->data, bc->message, job->len);
    }
    job->next = NULL;
    pthread_mutex_lock(&blooder_mu);
    if (blooder_tail != NULL)
    {
        blooder_tail->next = job;
    }
    else
    {
        blooder_head = job;
    }
    blooder_tail = job;
    pthread_cond_signal(&blooder_cv);
    pthread_mutex_unlock(&blooder_mu);
}

void Blooder_EnqueueSpawn(const uint8_t *data, uint64_t size)
{
    BlooderJob *job = (BlooderJob *)malloc(sizeof(BlooderJob));
    if (job == NULL)
    {
        return;
    }
    job->port = 0;
    job->kind = 2;
    job->len = size;
    job->data = (uint8_t *)malloc(job->len ? job->len : 1);
    if (job->data == NULL)
    {
        free(job);
        return;
    }
    if (job->len > 0 && data != NULL)
    {
        memcpy(job->data, data, job->len);
    }
    job->next = NULL;
    pthread_mutex_lock(&blooder_mu);
    if (blooder_tail != NULL)
    {
        blooder_tail->next = job;
    }
    else
    {
        blooder_head = job;
    }
    blooder_tail = job;
    pthread_cond_signal(&blooder_cv);
    pthread_mutex_unlock(&blooder_mu);
}

void Blooder_EnqueueDone(int64_t port)
{
    BlooderJob *job = (BlooderJob *)malloc(sizeof(BlooderJob));
    if (job == NULL)
    {
        return;
    }
    job->port = port;
    job->kind = 1;
    job->data = NULL;
    job->len = 0;
    job->next = NULL;
    pthread_mutex_lock(&blooder_mu);
    if (blooder_tail != NULL)
    {
        blooder_tail->next = job;
    }
    else
    {
        blooder_head = job;
    }
    blooder_tail = job;
    pthread_cond_signal(&blooder_cv);
    pthread_mutex_unlock(&blooder_mu);
}

BlooderJobRecord Blooder_JobPeek(int64_t timeout_ms)
{
    BlooderJobRecord rec = {0, 0, 0, 0};
    pthread_mutex_lock(&blooder_mu);
    if (blooder_head == NULL && timeout_ms < 0)
    {
        while (blooder_head == NULL)
        {
            pthread_cond_wait(&blooder_cv, &blooder_mu);
        }
    }
    else if (blooder_head == NULL && timeout_ms > 0)
    {
        struct timespec ts;
        clock_gettime(CLOCK_REALTIME, &ts);
        ts.tv_sec += timeout_ms / 1000;
        ts.tv_nsec += (timeout_ms % 1000) * 1000000L;
        if (ts.tv_nsec >= 1000000000L)
        {
            ts.tv_sec++;
            ts.tv_nsec -= 1000000000L;
        }
        pthread_cond_timedwait(&blooder_cv, &blooder_mu, &ts);
    }
    if (blooder_head != NULL)
    {
        rec.has = 1;
        rec.kind = blooder_head->kind;
        rec.port = blooder_head->port;
        rec.len = blooder_head->len;
    }
    pthread_mutex_unlock(&blooder_mu);
    return rec;
}

uint64_t Blooder_JobCopy(uint8_t *out, uint64_t cap)
{
    pthread_mutex_lock(&blooder_mu);
    uint64_t n = 0;
    if (blooder_head != NULL && out != NULL)
    {
        n = blooder_head->len < cap ? blooder_head->len : cap;
        memcpy(out, blooder_head->data, n);
    }
    pthread_mutex_unlock(&blooder_mu);
    return n;
}

void Blooder_JobPop(void)
{
    pthread_mutex_lock(&blooder_mu);
    BlooderJob *job = blooder_head;
    if (job != NULL)
    {
        blooder_head = job->next;
        if (blooder_head == NULL)
        {
            blooder_tail = NULL;
        }
        free(job->data);
        free(job);
    }
    pthread_mutex_unlock(&blooder_mu);
}

int64_t Blooder_AllocContainer(const uint8_t *data, uint64_t len)
{
    BytesContainer *bc = (BytesContainer *)malloc(sizeof(BytesContainer));
    if (bc == NULL)
    {
        return 0;
    }
    bc->message = malloc(len ? len : 1);
    if (bc->message == NULL)
    {
        free(bc);
        return 0;
    }
    if (len > 0)
    {
        memcpy(bc->message, data, len);
    }
    bc->size = (int)len;
    return (int64_t)(uintptr_t)bc;
}

static void *blooder_core_main(void *arg)
{
    (void)arg;
    if (RunCore == NULL)
    {
        fprintf(stderr, "blooder: RunCore export missing; core thread exiting\n");
        return NULL;
    }
    if (blood_thread_enter != NULL)
    {
        blood_thread_enter();
    }
    RunCore();
    if (blood_last_trap_code != NULL)
    {
        int32_t trap = blood_last_trap_code();
        if (trap != 0)
        {
            fprintf(stderr, "blooder: RunCore trapped (code %d); core thread exiting\n", trap);
        }
    }
    if (blood_thread_leave != NULL)
    {
        blood_thread_leave();
    }
    return NULL;
}

static pthread_once_t blooder_core_once = PTHREAD_ONCE_INIT;

static void blooder_start_core_once(void)
{
    pthread_t th;
    if (pthread_create(&th, NULL, blooder_core_main, NULL) != 0)
    {
        fprintf(stderr, "blooder: failed to create core thread; RPCs will queue forever\n");
        return;
    }
    pthread_detach(th);
}

void Blooder_StartCore(void)
{
    pthread_once(&blooder_core_once, blooder_start_core_once);
}

#endif /* __wasm32__ */
