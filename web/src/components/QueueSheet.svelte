<script>
  import * as Drawer from '$lib/components/ui/drawer';
  import { CornerDownRight, ListEnd } from '@lucide/svelte';
  import { registerOverlay } from '../lib/overlays.svelte.js';

  // Touch stand-in for Enter / Alt+Enter while a reply is running: the two
  // ways a message can be queued behind it. Opened by holding the send button.
  let { open = $bindable(false), onPick } = $props();

  $effect(() => {
    if (open) return registerOverlay(() => (open = false));
  });

  const kinds = [
    { kind: 'steer', icon: CornerDownRight, label: 'Steer' },
    { kind: 'follow_up', icon: ListEnd, label: 'Follow Up' },
  ];
</script>

<Drawer.Root bind:open>
  <Drawer.Content>
    <Drawer.Title class="sr-only">Queue message</Drawer.Title>

    <div class="min-h-0 flex-1 overflow-y-auto px-2 pb-2 pt-1">
      {#each kinds as k (k.kind)}
        <button
          type="button"
          class="flex w-full items-center gap-3 rounded-lg px-2 py-3 text-left hover:bg-accent"
          onclick={() => onPick?.(k.kind)}
        >
          <span class="flex size-10 shrink-0 items-center justify-center rounded-full bg-accent">
            <k.icon class="size-5" strokeWidth={1.75} aria-hidden="true" />
          </span>
          <span class="min-w-0 flex-1 text-sm">{k.label}</span>
        </button>
      {/each}
    </div>
  </Drawer.Content>
</Drawer.Root>
