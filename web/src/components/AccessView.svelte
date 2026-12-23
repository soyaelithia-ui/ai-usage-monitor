<script lang="ts">
  import { onMount } from 'svelte';
  import { cancelAccess, claimAccess, fetchAccessRequest, requestAccess } from '../lib/api';
  import type { AccessRequest, AccessRequestStatus, SessionStatus } from '../lib/types';

  interface Props {
    initialNotice?: string;
    onAuthenticated: (csrf: string, session: SessionStatus) => void;
  }

  let { initialNotice = '', onAuthenticated }: Props = $props();

  type Phase = 'requesting' | 'claiming' | 'cancelled' | 'error' | AccessRequestStatus;

  const POLL_MS = 1500;

  let phase = $state<Phase>('requesting');
  let code = $state('');
  let errorMsg = $state('');
  let notice = $state('');

  let timer: ReturnType<typeof setInterval> | null = null;
  let stopped = false;
  let polling = false;
  let claiming = false;
  let seq = 0;

  const formattedCode = $derived(
    code.length === 8 ? `${code.slice(0, 4)}-${code.slice(4)}` : code,
  );

  const stateMessage = $derived(
    phase === 'denied'
      ? 'La solicitud fue denegada desde la terminal del servidor.'
      : phase === 'expired'
        ? 'La solicitud caducó antes de ser aprobada.'
        : phase === 'claimed'
          ? 'La solicitud ya fue utilizada. Solicita una nueva.'
          : phase === 'cancelled'
            ? 'Solicitud cancelada.'
            : phase === 'error'
              ? 'No se pudo completar la solicitud.'
              : 'La solicitud ya no está disponible.',
  );

  $effect(() => {
    if (initialNotice) notice = initialNotice;
  });

  onMount(() => {
    void restoreRequest();
    return () => {
      stopped = true;
      stopPolling();
    };
  });

  function errorMessage(err: unknown): string {
    return err instanceof Error ? err.message : 'No se pudo completar la solicitud';
  }

  function stopPolling(): void {
    if (timer !== null) {
      clearInterval(timer);
      timer = null;
    }
  }

  function startPolling(): void {
    if (timer !== null || stopped) return;
    timer = setInterval(() => {
      void poll();
    }, POLL_MS);
  }

  function applyRequest(req: AccessRequest): void {
    if (stopped) return;
    if (req.code) code = req.code;
    switch (req.status) {
      case 'pending':
        phase = 'pending';
        startPolling();
        break;
      case 'approved':
        stopPolling();
        void claim();
        break;
      case 'denied':
      case 'expired':
      case 'claimed':
        stopPolling();
        phase = req.status;
        break;
      case 'none':
        stopPolling();
        phase = 'none';
        break;
    }
  }

  async function restoreRequest(): Promise<void> {
    const mySeq = ++seq;
    try {
      const req = await fetchAccessRequest();
      if (mySeq === seq && !stopped) applyRequest(req);
    } catch (err) {
      if (mySeq !== seq || stopped) return;
      phase = 'error';
      errorMsg = errorMessage(err);
    }
  }

  async function startRequest(): Promise<void> {
    const mySeq = ++seq;
    stopPolling();
    code = '';
    errorMsg = '';
    phase = 'requesting';
    try {
      const req = await requestAccess();
      if (mySeq !== seq || stopped) return;
      applyRequest(req);
    } catch (err) {
      if (mySeq !== seq || stopped) return;
      phase = 'error';
      errorMsg = errorMessage(err);
    }
  }

  async function poll(): Promise<void> {
    if (polling || stopped) return;
    const mySeq = seq;
    polling = true;
    try {
      const req = await fetchAccessRequest();
      if (mySeq !== seq || stopped) return;
      applyRequest(req);
    } catch (err) {
      if (mySeq === seq && !stopped) errorMsg = errorMessage(err);
    } finally {
      polling = false;
    }
  }

  async function claim(): Promise<void> {
    if (claiming || stopped) return;
    claiming = true;
    phase = 'claiming';
    errorMsg = '';
    try {
      const sess = await claimAccess();
      if (stopped) return;
      if (!sess) {
        phase = 'pending';
        startPolling();
        return;
      }
      onAuthenticated(sess.csrf, sess);
    } catch (err) {
      phase = 'error';
      errorMsg = errorMessage(err);
    } finally {
      claiming = false;
    }
  }

  async function cancel(): Promise<void> {
    const mySeq = ++seq;
    stopPolling();
    phase = 'requesting';
    try {
      await cancelAccess();
      if (mySeq !== seq || stopped) return;
      phase = 'cancelled';
      errorMsg = '';
    } catch (err) {
      if (mySeq !== seq || stopped) return;
      phase = 'error';
      errorMsg = errorMessage(err);
    }
  }
</script>

<div class="access-shell">
  <main class="access-card" id="access-view">
    <div class="access-brand">
      <span class="brand-mark" aria-hidden="true">
        <svg viewBox="0 0 20 20" width="18" height="18" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round">
          <path d="M4 14v-4M8 14V6M12 14V9M16 14V5" />
        </svg>
      </span>
      <span>AI Usage Monitor</span>
    </div>

    <h1>Solicitar acceso</h1>

    {#if notice}
      <p class="access-notice" role="status">{notice}</p>
    {/if}

    {#if phase === 'requesting'}
      <p class="muted-text">Preparando la solicitud…</p>
    {:else if phase === 'none'}
      <p class="muted-text">Solicita acceso para generar un código de aprobación.</p>
      <button type="button" class="access-cta" onclick={startRequest}>Solicitar acceso</button>
    {:else if phase === 'pending' || phase === 'approved' || phase === 'claiming'}
      <p class="access-lead">
        Un operador debe aprobar este navegador desde la terminal de la máquina que ejecuta el servidor.
      </p>

      <div class="access-code-block">
        <span class="access-code-label">Código de solicitud</span>
        <code class="access-code">{formattedCode}</code>
      </div>

      <p class="muted-text">
        En la terminal ejecuta <code>ai-usage-monitor approve {formattedCode}</code> o responde al
        prompt interactivo.
      </p>

      {#if phase === 'claiming'}
        <p class="muted-text">Aprobado. Abriendo tu panel…</p>
      {:else}
        <p class="muted-text access-wait">
          <span class="access-pulse" aria-hidden="true"></span> Esperando aprobación…
        </p>
      {/if}

      {#if phase === 'pending'}
        <button type="button" class="access-secondary" onclick={cancel}>Cancelar</button>
      {/if}
    {:else}
      <p class="access-state" role="status">{stateMessage}</p>
      <button type="button" class="access-cta" onclick={startRequest}>Solicitar de nuevo</button>
    {/if}

    <p id="error" class="access-error" role="alert" aria-live="assertive">{errorMsg}</p>
  </main>
</div>
