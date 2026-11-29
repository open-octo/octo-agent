<script lang="ts">
  import { t } from '../../lib/i18n'

  // One server-side search step as it arrives from the WS stream.
  export interface ServerToolStep {
    id: string
    kind: string
    action: string
    queries?: string[]
    url?: string
    pattern?: string
    status: string // started | completed | failed
    error?: string
    sources?: ServerToolSource[]
    page?: { url: string; title?: string; published_at?: string }
  }

  export interface ServerToolSource {
    title: string
    url: string
    snippet?: string
    site_name?: string
    published_at?: string
  }

  let { steps }: { steps: ServerToolStep[] } = $props()

  function label(step: ServerToolStep): string {
    switch (step.action) {
      case 'search':
        return step.queries?.length
          ? $t('server_tool.searching').replace('{q}', step.queries.join(', '))
          : $t('server_tool.searching_generic')
      case 'open_page':
        return step.url || $t('server_tool.opening_generic')
      case 'find_in_page':
        return step.pattern ? `${step.url ?? $t('server_tool.opening_generic')} — "${step.pattern}"` : (step.url ?? $t('server_tool.opening_generic'))
      default:
        return step.action
    }
  }

  function resultCount(step: ServerToolStep): number {
    return step.sources?.length ?? 0
  }
</script>

{#if steps.length > 0}
  <div class="server-tool-card">
    {#each steps as step (step.id)}
      <div class="step-row">
        <span class="step-icon">
          {#if step.status === 'started'}
            <span class="step-spinner"></span>
          {:else if step.status === 'failed'}
            <span class="step-fail">✗</span>
          {:else}
            <span class="step-done">✓</span>
          {/if}
        </span>
        <span class="step-label">{label(step)}</span>
        {#if step.status === 'completed' && resultCount(step) > 0}
          <span class="step-count">{resultCount(step)} {$t('server_tool.results')}</span>
        {/if}
      </div>
      {#if step.status === 'completed' && step.sources?.length}
        <div class="step-results">
          {#each step.sources as src}
            <div class="search-row">
              <a href={src.url} target="_blank" rel="noopener noreferrer" class="search-title">{src.title}</a>
              <span class="search-url mono">{src.url}</span>
            </div>
          {/each}
        </div>
      {/if}
    {/each}
  </div>
{/if}

<style>
  .server-tool-card {
    margin: 4px 0;
    padding: 6px 0;
  }
  .step-row {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 2px 0;
    font-size: 12px;
    color: var(--text-dim);
  }
  .step-icon {
    width: 14px;
    text-align: center;
  }
  .step-spinner {
    display: inline-block;
    width: 10px;
    height: 10px;
    border: 1.5px solid var(--accent);
    border-top-color: transparent;
    border-radius: 50%;
    animation: spin 0.6s linear infinite;
  }
  .step-done {
    color: var(--accent);
    font-weight: 600;
  }
  .step-fail {
    color: var(--error);
    font-weight: 600;
  }
  .step-label {
    flex: 1;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .step-count {
    font-size: 11px;
    color: var(--text-dim);
  }
  .step-results {
    margin-left: 20px;
    padding-left: 8px;
    border-left: 2px solid var(--border);
  }
  .search-row {
    padding: 2px 0;
    font-size: 12px;
  }
  .search-title {
    color: var(--accent);
    text-decoration: none;
  }
  .search-title:hover {
    text-decoration: underline;
  }
  .search-url {
    margin-left: 6px;
    font-size: 11px;
    color: var(--text-dim);
  }
  @keyframes spin {
    to { transform: rotate(360deg); }
  }
</style>
