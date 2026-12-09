<script>
  import { S, init, go, toggleNav, toggleWidget } from './lib/store.svelte.js';
  import Logo from './lib/ui/Logo.svelte';
  import Icon from './lib/ui/Icon.svelte';
  import Led from './lib/ui/Led.svelte';
  import StatusBar from './lib/StatusBar.svelte';
  import Toasts from './lib/Toasts.svelte';
  import ConfirmHost from './lib/ConfirmHost.svelte';
  import EditorBadge from './lib/EditorBadge.svelte';
  import AskCard from './lib/AskCard.svelte';
  import ThinkingWall from './lib/ThinkingWall.svelte';
  import ConnectingSplash from './lib/ConnectingSplash.svelte';
  import CommandPalette from './lib/CommandPalette.svelte';
  import Shortcuts from './lib/Shortcuts.svelte';
  import QuickChat from './lib/QuickChat.svelte';
  import Onboarding from './pages/Onboarding.svelte';
  import NotifyBell from './lib/NotifyBell.svelte';

  import Today from './pages/Today.svelte';
  import Chat from './pages/Chat.svelte';
  import ChatWidget from './pages/ChatWidget.svelte';
  import ToolWidget from './pages/ToolWidget.svelte';
  import Tasks from './pages/Tasks.svelte';
  import Trackers from './pages/Trackers.svelte';
  import Memory from './pages/Memory.svelte';
  import Knowledge from './pages/Knowledge.svelte';
  import Tools from './pages/Tools.svelte';
  import Autonomy from './pages/Autonomy.svelte';
  import Library from './pages/Library.svelte';
  import StatusSheet from './lib/StatusSheet.svelte';
  import BriefingReader from './lib/BriefingReader.svelte';
  import ArtifactViewer from './lib/ArtifactViewer.svelte';
  import MToday from './mobile/MToday.svelte';
  import MMemory from './mobile/MMemory.svelte';
  import Hint from './lib/ui/Hint.svelte';
  import { PAGE_HELP } from './lib/help.js';
  import Settings from './pages/Settings.svelte';
  import Usage from './pages/Usage.svelte';
  import PageInfo from './pages/PageInfo.svelte';
  import SideRail from './pages/SideRail.svelte';
  import { taskAsksForChat, ASKS_ON_TODAY } from './lib/chatAsks.js';

  init();
  // a window opened with ?view=wall is just the thinking wall (for a second display); it stays view-only
  const wallOnly = new URLSearchParams(location.search).get('view') === 'wall';
  if (wallOnly) S.wallOpen = true;

  // iOS: env(safe-area-inset-top) is correct on its own on a notched/Dynamic-Island phone opened as a home-screen
  // app, but a plain Safari tab reports 0 there even once its own address bar has collapsed and the notch now
  // overlaps the page — the top row then sits partly under it, unreachable. There is no way to measure that
  // collapsed-chrome case from CSS, so this is a fixed floor, applied only for iOS in a normal browser tab (not
  // standalone, which already gets a real inset) and only below the width a phone actually has, not just any
  // narrow window.
  if (typeof navigator !== 'undefined' && typeof matchMedia === 'function') {
    const iOS = /iP(hone|od|ad)/.test(navigator.userAgent) || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);
    const standalone = navigator.standalone === true || matchMedia('(display-mode: standalone)').matches;
    if (iOS && !standalone && innerWidth <= 500) {
      document.documentElement.style.setProperty('--ios-safari-top-floor', '20px');
    }
  }

  // phone-sized: the sidebar becomes a slide-in drawer, the right widget rail is dropped, pages get the full width
  const mq = typeof matchMedia === 'function' ? matchMedia('(max-width: 820px)') : null;
  let small = $state(!!mq?.matches); // the viewport is phone-sized
  let desktopView = $state((() => { try { return localStorage.getItem('assistant.desktopView') === '1'; } catch { return false; } })());
  const narrow = $derived(small && !desktopView);
  let drawer = $state(false); // the "More" sheet on a phone
  $effect(() => { if (!mq) return; const f = () => { small = mq.matches; if (!small) drawer = false; }; mq.addEventListener('change', f); return () => mq.removeEventListener('change', f); });
  // the tab title and the brand follow the chosen display name (Settings → personality)
  $effect(() => { document.title = S.status?.name || 'Atlas'; });
  $effect(() => { S.page; drawer = false; });
  $effect(() => { S.narrow = narrow; });
  function setDesktopView(on) { desktopView = on; drawer = false; try { localStorage.setItem('assistant.desktopView', on ? '1' : '0'); } catch {} }
  // bottom bar on a phone: the four things used all day; everything else lives under "More"
  const tabs = ['today', 'chat', 'tasks', 'memory'];
  const moreOn = $derived(!tabs.includes(S.page));
  // on a phone the right rail (tool inspector) is a bottom sheet, shown only while something is selected
  const sheet = $derived(narrow && S.page === 'tools' && !!S.selectedTool);
  const closeSheet = () => { S.selectedTool = null; };
  const menu = () => toggleNav();

  const pages = [
    { id: 'today', label: 'Today', icon: 'today' },
    { id: 'chat', label: 'Chat', icon: 'chat' },
    { id: 'tasks', label: 'Tasks', icon: 'tasks' },
    { id: 'trackers', label: 'Trackers', icon: 'table' },
    { id: 'memory', label: 'Memory', icon: 'memory' },
    { id: 'knowledge', label: 'Knowledge', icon: 'kb' },
    { id: 'tools', label: 'Tools & MCP', icon: 'tools' },
    { id: 'autonomy', label: 'Autonomy', icon: 'auto' },
    { id: 'library', label: 'Library', icon: 'library' },
    { id: 'usage', label: 'Usage', icon: 'usage' },
    { id: 'settings', label: 'Settings', icon: 'settings' },
  ];
  const cur = $derived(pages.find((p) => p.id === S.page) || pages[0]);
  $effect(() => { if (S.page && !pages.some((p) => p.id === S.page)) go('today'); });
  const setup = $derived(S.status?.setup);
  const showOb = $derived(!!setup);
  // Ask ownership, so the same ask never renders twice on one screen: the Chat page owns web-chat
  // questions of the open topic (inline at its transcript bottom) and task-born questions (pinned
  // above its composer — taskAsksForChat); wide-screen approvals live in its thinking panel, a narrow
  // chat shows them here. Today (wide) renders the first ASKS_ON_TODAY as big answerable cards itself,
  // so this bar carries only the overflow; the phone's Today has no cards of its own. Every ask that
  // no page owns must fall through to this bar — nothing may be orphaned.
  const otherAsks = $derived.by(() => {
    if (S.page === 'chat') {
      const pinned = new Set(taskAsksForChat(S.asks).map((a) => a.id));
      return S.asks.filter((a) =>
        a.kind === 'confirm' ? narrow : !pinned.has(a.id) && !(a.is_chat && a.chat_channel === 'web' && (a.chat_topic || '') === S.chatTopic)
      );
    }
    if (S.page === 'today' && !narrow) return S.asks.slice(ASKS_ON_TODAY);
    return S.asks;
  });
</script>

{#if !wallOnly}
<div class="shell" class:mobile={narrow} class:sheet class:drawer class:nav-c={!narrow && !S.navOpen} class:w-c={!narrow && !S.widgetOpen}>
  <header class="top">
    {#if !narrow}<button class="ico" onclick={menu} title="Toggle menu"><Icon name="menu" /></button>{/if}
    <div class="brand"><Logo size={24} /><span class="wm">{S.status?.name || 'Atlas'}</span></div>
    <span class="sep"></span>
    <span class="pg">{cur.label}</span>
    {#if PAGE_HELP[cur.id]}<Hint title={cur.label} text={PAGE_HELP[cur.id]} />{/if}
    <span class="grow"></span>
    {#if S.status?.thinking}<span class="act"><Led state="ok" pulse size={8} /> working</span>{/if}
    {#if !(narrow && S.editor.editor)}<EditorBadge />{/if}
    <button class="ico" onclick={() => (S.searchOpen = true)} title="Search everything (⌘K)"><Icon name="search" /></button>
    <button class="ico" onclick={() => (S.quickChatOpen = true)} title="Quick chat (⌘J)"><Icon name="send" size={13} /></button>
    <button class="ico kbd" onclick={() => (S.shortcutsOpen = true)} title="Keyboard shortcuts (⌘/)">⌘</button>
    {#if narrow}<StatusSheet />{/if}
    <NotifyBell />
    {#if small && desktopView}<button class="ico" onclick={() => setDesktopView(false)} title="Back to the phone layout"><Icon name="panel" /></button>{/if}
    {#if !narrow}<button class="ico" onclick={toggleWidget} title="Toggle widgets"><Icon name="panel" /></button>{/if}
  </header>

  <nav class="nav">
    {#each pages as p}
      <button class="ni" class:on={S.page === p.id} onclick={() => go(p.id)} title={p.label}>
        <span class="ic"><Icon name={p.icon} size={15} /></span>
        {#if S.navOpen || narrow}<span>{p.label}</span>{/if}
        {#if p.id === 'chat' && S.asks.length}<span class="dot"></span>{/if}
      </button>
    {/each}
  </nav>

  <main class="main">
    {#if otherAsks.length}
      <div class="askbar">{#each otherAsks as a (a.id)}<AskCard ask={a} compact />{/each}</div>
    {/if}
    <div class="pagebox">
      {#if setup}
        <PageInfo />
      {:else if S.page === 'today'}{#if narrow}<MToday />{:else}<Today />{/if}
      {:else if S.page === 'chat'}<Chat />
      {:else if S.page === 'tasks'}<Tasks />
      {:else if S.page === 'trackers'}<Trackers />
      {:else if S.page === 'memory'}{#if narrow}<MMemory />{:else}<Memory />{/if}
      {:else if S.page === 'knowledge'}<Knowledge />
      {:else if S.page === 'tools'}<Tools />
      {:else if S.page === 'autonomy'}<Autonomy />
      {:else if S.page === 'library'}<Library />
      {:else if S.page === 'usage'}<Usage />
      {:else if S.page === 'settings'}<Settings />
      {/if}
    </div>
  </main>

  <aside class="wid">
    {#if sheet}<button type="button" class="sheetx" onclick={closeSheet}>✕ close</button>{/if}
    {#if S.page === 'chat'}<ChatWidget />
    {:else if S.page === 'tools'}<ToolWidget />
    {:else}<SideRail />
    {/if}
  </aside>

  {#if narrow}
    <nav class="tabbar" aria-label="main">
      {#each tabs as id}
        {@const p = pages.find((x) => x.id === id)}
        <button type="button" class="tb" class:on={S.page === id} onclick={() => go(id)}>
          <Icon name={p.icon} size={20} /><span>{p.label}</span>
          {#if id === 'chat' && S.asks.length}<i class="dot"></i>{/if}
        </button>
      {/each}
      <button type="button" class="tb" class:on={moreOn || drawer} onclick={() => (drawer = !drawer)}>
        <Icon name="menu" size={20} /><span>More</span>
      </button>
    </nav>
    {#if drawer}
      <button type="button" class="backdrop" aria-label="close" onclick={() => (drawer = false)}></button>
      <div class="more" role="menu">
        {#each pages.filter((p) => !tabs.includes(p.id)) as p}
          <button type="button" class="mi" class:on={S.page === p.id} onclick={() => go(p.id)}>
            <Icon name={p.icon} size={20} /><span>{p.label}</span>
          </button>
        {/each}
        <button type="button" class="mi wide" onclick={() => setDesktopView(true)}><Icon name="panel" size={20} /><span>Desktop view</span></button>
      </div>
    {/if}
  {/if}
  {#if !narrow}<StatusBar />{/if}
</div>
{/if}

{#if showOb}<Onboarding />{/if}
<BriefingReader />
<ArtifactViewer />
<CommandPalette />
<Shortcuts />
<QuickChat />
<ThinkingWall />
<ConnectingSplash />
<Toasts />
<ConfirmHost />

<style>
  .shell { height: 100%; display: grid; grid-template-columns: 158px minmax(0, 1fr) 286px; grid-template-rows: 38px minmax(0, 1fr) 24px; grid-template-areas: 'top top top' 'nav main wid' 'sb sb sb'; }
  .shell.nav-c { grid-template-columns: 42px minmax(0, 1fr) 286px; }
  .shell.w-c { grid-template-columns: 158px minmax(0, 1fr) 0; }
  .shell.nav-c.w-c { grid-template-columns: 42px minmax(0, 1fr) 0; }
  .top { grid-area: top; display: flex; align-items: center; gap: 10px; padding: 0 8px; background: var(--panel-bg); border-bottom: 1px solid var(--line-2); box-shadow: 0 1px 12px rgb(var(--rgb-fg) / 0.06); }
  /* centred both ways: on a phone every button has a 30px minimum height, which left the icon stuck at the top of it */
  .ico { background: none; border: 0; color: var(--ico); padding: 3px; display: flex; align-items: center; justify-content: center; } .ico:hover { color: var(--ico-hi); }
  .ico.kbd { font-size: 13px; font-weight: 700; }
  .brand { display: flex; align-items: center; gap: 8px; }
  .wm { font-weight: 700; letter-spacing: 0.32em; font-size: 15px; background: linear-gradient(90deg, var(--fg), var(--accent)); -webkit-background-clip: text; background-clip: text; color: transparent; filter: drop-shadow(0 0 4px rgb(var(--rgb-fg) / 0.45)); }
  .sep { width: 1px; height: 18px; background: var(--line-2); }
  .pg { text-transform: uppercase; letter-spacing: 0.14em; font-size: var(--fs-sm); color: var(--fg-dim); }
  .act { display: inline-flex; align-items: center; gap: 6px; font-size: var(--fs-sm); color: var(--fg); text-transform: uppercase; letter-spacing: 0.07em; }
  .nav { grid-area: nav; background: var(--panel-bg); border-right: 1px solid var(--line-2); padding: 6px 0; display: flex; flex-direction: column; gap: 1px; overflow: hidden; }
  .ni { display: flex; align-items: center; gap: 9px; padding: 6px 12px; background: none; border: 0; border-left: 2px solid transparent; color: var(--fg-dim); text-align: left; text-transform: uppercase; letter-spacing: 0.08em; font-size: var(--fs-sm); font-weight: 400; position: relative; white-space: nowrap; }
  .nav-c .ni { padding: 7px 0; justify-content: center; }
  .ic { display: inline-flex; color: var(--ico); }
  .ni:hover { color: var(--fg); background: var(--bg-2); } .ni:hover .ic { color: var(--ico-hi); }
  .ni.on .ic { color: var(--ico-hi); filter: drop-shadow(0 0 3px rgba(106, 169, 189, 0.55)); }
  .ni.on { color: var(--fg-hi); border-left-color: var(--fg); background: linear-gradient(90deg, rgb(var(--rgb-fg) / 0.12), transparent); text-shadow: var(--glow-sm); }
  .dot { position: absolute; right: 8px; width: 6px; height: 6px; border-radius: 50%; background: var(--attn); box-shadow: var(--glow-attn); animation: pulse 1s infinite; }
  .main { grid-area: main; min-width: 0; min-height: 0; display: flex; flex-direction: column; gap: 6px; padding: 6px; }
  .pagebox { flex: 1; min-height: 0; }
  .askbar { flex: none; border: 1px solid var(--attn); background: var(--attn-bg); box-shadow: var(--glow-attn); padding: 5px 8px; display: flex; flex-direction: column; gap: 6px; }
  .wid { grid-area: wid; min-width: 0; min-height: 0; background: transparent; border-left: 1px solid var(--line-2); padding: 6px; display: flex; flex-direction: column; gap: 6px; overflow: auto; }
  /* the right panel is a fixed, narrow column: a button row built for a wider page must wrap here
     instead of quietly overflowing past its own edge */
  .wid :global(.row), .wid :global(.actions) { flex-wrap: wrap; row-gap: 6px; }
  .w-c .wid { display: none; }
  /* ── phone layout ── */
  .backdrop { position: fixed; inset: 0; z-index: 110; background: rgba(0, 0, 0, 0.6); border: 0; padding: 0; }
  .shell.mobile { --sat: max(env(safe-area-inset-top), var(--ios-safari-top-floor, 0px)); grid-template-columns: minmax(0, 1fr); grid-template-rows: calc(46px + var(--sat)) minmax(0, 1fr) auto; grid-template-areas: 'top' 'main' 'tabs'; height: 100dvh; }
  .shell.mobile .top { padding-top: var(--sat); padding-left: var(--gl); padding-right: var(--gr); gap: 8px; align-items: center; }
  .shell.mobile .brand .wm, .shell.mobile .sep, .shell.mobile .act { display: none; }
  .shell.mobile .wid { display: none; }
  .shell.mobile.sheet .wid { display: flex; position: fixed; z-index: 100; left: 0; right: 0; bottom: 0; top: calc(64px + var(--sat)); background: var(--bg); border-left: 0; border-top: 1px solid var(--line-3); box-shadow: 0 -8px 28px rgba(0, 0, 0, 0.6); padding-bottom: env(safe-area-inset-bottom); }
  .sheetx { flex: none; align-self: flex-end; background: none; border: 1px solid var(--line-2); color: var(--fg-dim); padding: 3px 12px; }
  /* iPhone: keep everything off the screen edge — the rounded corners, the edge-swipe back gesture and (in landscape) the notch swallow taps there */
  .shell.mobile { --gl: max(12px, env(safe-area-inset-left)); --gr: max(12px, env(safe-area-inset-right)); }
  .shell.mobile .main { padding: 6px var(--gr) 4px var(--gl); }
  .shell.mobile .top { padding-left: var(--gl); padding-right: var(--gr); }
  .shell.mobile .tabbar { padding-left: env(safe-area-inset-left); padding-right: env(safe-area-inset-right); padding-bottom: max(env(safe-area-inset-bottom), 4px); }
  .shell.mobile .more { padding-left: env(safe-area-inset-left); padding-right: env(safe-area-inset-right); }
  /* iOS zooms into any field under 16px when it is focused */
  .shell.mobile :global(input), .shell.mobile :global(textarea), .shell.mobile :global(select) { font-size: 16px; }
  /* tables become stacked rows on a phone (headers hidden; each row wraps its cells) */
  .shell.mobile :global(table.t), .shell.mobile :global(table.t tbody) { display: block; width: 100%; }
  .shell.mobile :global(table.t thead) { display: none; }
  .shell.mobile :global(table.t tr) { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 12px; padding: 10px 12px; border-bottom: 1px solid var(--line); }
  .shell.mobile :global(table.t td) { display: block; padding: 0; border: 0; width: auto !important; max-width: 100%; }
  .shell.mobile :global(table.t td[colspan]) { flex: 1 1 100%; }
  .shell.mobile :global(table.t td.end) { margin-left: auto; }
  .shell.mobile :global(.btn), .shell.mobile :global(button.tab) { min-height: 36px; }
  .shell.mobile :global(.updstamp) { display: none; }
  .shell.mobile :global(.bar) { flex-wrap: wrap; row-gap: 6px; }
  .shell.mobile .nav { display: none; }
  .shell.mobile .nav-old { background: var(--bg); position: fixed; z-index: 120; top: 0; bottom: 0; left: 0; width: 236px; padding-top: calc(env(safe-area-inset-top) + 8px); transform: translateX(-102%); transition: transform 0.2s ease; box-shadow: 8px 0 28px rgba(0, 0, 0, 0.6); overflow: auto; }
  .tabbar { grid-area: tabs; display: grid; grid-template-columns: repeat(5, 1fr); background: var(--panel-bg); border-top: 1px solid var(--line-2); padding-bottom: env(safe-area-inset-bottom); }
  .tb { position: relative; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 2px; min-height: 46px; padding: 4px 2px; background: none; border: 0; border-top: 2px solid transparent; color: var(--fg-mute); font-size: 10px; text-transform: uppercase; letter-spacing: 0.06em; }
  .tb.on { color: var(--fg-hi); border-top-color: var(--accent); background: linear-gradient(180deg, rgb(var(--rgb-fg) / 0.1), transparent); }
  .tb .dot, .mi .dot { position: absolute; top: 6px; right: 26%; }
  .more { position: fixed; z-index: 120; left: 0; right: 0; bottom: calc(46px + env(safe-area-inset-bottom)); display: grid; grid-template-columns: repeat(3, 1fr); background: var(--bg); border-top: 1px solid var(--line-3); box-shadow: 0 -10px 30px rgba(0, 0, 0, 0.6); }
  .mi { position: relative; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 5px; min-height: 76px; padding: 8px 4px; background: var(--bg); border: 0; border-right: 1px solid var(--line); border-bottom: 1px solid var(--line); color: var(--fg-dim); font-size: 11px; text-transform: uppercase; letter-spacing: 0.06em; }
  .mi.on { color: var(--fg-hi); background: var(--bg-2); }
  .mi.wide { grid-column: 1 / -1; min-height: 52px; flex-direction: row; gap: 10px; color: var(--fg-mute); }
  .shell.mobile .ni { padding: 11px 16px; font-size: 12px; }
</style>
