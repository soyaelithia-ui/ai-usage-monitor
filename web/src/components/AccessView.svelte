<script lang="ts">
  import { onMount } from 'svelte';
  import { accessRequest, claimAccess } from '../lib/api';
  import type { SessionStatus } from '../lib/types';

  interface Props {
    initialNotice?: string;
    onAuthenticated: (csrf: string, expiresAt: string, session?: SessionStatus) => void;
  }

  let { initialNotice = '', onAuthenticated }: Props = $props();

  let code = $state('');
  let errorMsg = $state('');
  let busy = $state(true);

  async function update(method: 'GET' | 'POST' | 'DELETE') {
    busy = true;
    try {
      const req = await accessRequest(method);
      code = req.status === 'pending' || req.status === 'approved' ? req.code ?? '' : '';
      errorMsg = req.status === 'denied' ? 'Solicitud denegada' : req.status === 'expired' ? 'La solicitud caducó' : '';
      if (req.status === 'approved') {
        const sess = await claimAccess();
        if (sess) onAuthenticated(sess.csrf, sess.expiresAt, sess);
      }
    } catch (err) {
      errorMsg = err instanceof Error ? err.message : 'Error de autenticación';
    } finally {
      busy = false;
    }
  }

  onMount(() => { void update('GET'); });
</script>

<div class="access-shell">
  <main class="access-card">
    <div class="access-brand">
      <span class="brand-mark" aria-hidden="true">
        <svg viewBox="0 0 20 20" width="18" height="18" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round">
          <path d="M4 14v-4M8 14V6M12 14V9M16 14V5" />
        </svg>
      </span>
      <span>AI Usage Monitor</span>
    </div>

    <h1>Iniciar sesión</h1>

    <div id="access-form">
      {#if code}
        <p>Aprueba este código en la terminal: <strong id="request-code">{code}</strong></p>
        <button class="access-cta" disabled={busy} onclick={() => update('GET')}>Comprobar aprobación</button>
        <button disabled={busy} onclick={() => update('DELETE')}>Cancelar solicitud</button>
      {:else}
        <button class="access-cta" disabled={busy} onclick={() => update('POST')}>Solicitar acceso</button>
      {/if}
      <p id="error" class="access-error" role="alert">{errorMsg || initialNotice}</p>
    </div>
  </main>
</div>
