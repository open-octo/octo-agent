<script lang="ts">
  import { t } from '../../lib/i18n'
  import { renderMarkdown, setupCopyButtons } from '../../lib/markdown'
  import { setupMermaid } from '../../lib/mermaid'

  let { text }: { text: string } = $props()

  // A closed <details> still renders its children eagerly. Long transcripts
  // carry hundreds of reasoning blocks, so parsing/highlighting all their
  // markdown on session open was a major part of the slow open. Render the
  // body only once the user opens the block for the first time (and keep it
  // mounted afterwards so toggling is instant).
  let opened = $state(false)

  function setupBody(el: HTMLElement) {
    const copy = setupCopyButtons(el)
    const mermaid = setupMermaid(el)
    return { destroy: () => { copy.destroy(); mermaid.destroy() } }
  }
</script>

<details class="think-block" ontoggle={(e) => { if ((e.currentTarget as HTMLDetailsElement).open) opened = true }}>
  <summary class="think-summary">
    <iconify-icon icon="ant-design:bulb-outlined" width="13"></iconify-icon>
    <span>{$t('chat.thoughts')}</span>
    <iconify-icon icon="lucide:chevron-right" width="13" class="think-chev"></iconify-icon>
  </summary>
  {#if opened}
    <div class="think-body" use:setupBody>{@html renderMarkdown(text)}</div>
  {/if}
</details>
