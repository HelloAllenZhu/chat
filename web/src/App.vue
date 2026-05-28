<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref } from 'vue';
import {
  X,
  CheckCheck,
  Copy,
  Image as ImageIcon,
  Lock,
  Paperclip,
  Send,
  Smile,
  Users,
  Video,
  Wifi,
  WifiOff,
} from 'lucide-vue-next';
import {
  browserSupportsCrypto,
  decryptJSON,
  encryptJSON,
  generateRoomSecret,
  importRoomKey,
  randomMessageID,
  type EncryptedPayload,
} from './lib/crypto';

type ConnectionState = 'idle' | 'connecting' | 'connected' | 'closed';
type MessageKind = 'text' | 'image' | 'video' | 'room_meta';

interface UserInfo {
  id: string;
  nick: string;
}

interface PlainPayload {
  kind: MessageKind;
  text?: string;
  dataUrl?: string;
  fileName?: string;
  mimeType?: string;
  size?: number;
  roomName?: string;
}

interface TextSegment {
  text: string;
  href?: string;
}

interface ServerEvent {
  type: 'welcome' | 'user_joined' | 'user_left' | 'chat' | 'read' | 'invite_created' | 'error';
  roomId?: string;
  userId?: string;
  nick?: string;
  users?: UserInfo[];
  messageId?: string;
  senderId?: string;
  senderNick?: string;
  readerId?: string;
  readerNick?: string;
  iv?: string;
  ciphertext?: string;
  sentAt?: number;
  readAt?: number;
  inviteToken?: string;
  expiresAt?: number;
  reason?: string;
}

interface ChatMessage {
  id: string;
  senderId: string;
  senderNick: string;
  payload: PlainPayload;
  sentAt: number;
  self: boolean;
  status: 'sending' | 'sent' | 'failed';
  readBy: Record<string, string>;
}

interface SystemNotice {
  id: string;
  text: string;
  at: number;
}

const commonEmojis = ['😀', '😂', '😊', '😍', '😎', '🤝', '👍', '👏', '🙏', '🎉', '🔥', '✅', '❤️', '💡', '📌', '🚀'];
const maxFileSize = 8 * 1024 * 1024;
const roomNameSuffix = '(临时加密聊天室)';

const roomId = ref('');
const roomSecret = ref('');
const roomKey = ref<CryptoKey | null>(null);
const inviteToken = ref('');
const roomName = ref('');
const roomNameInput = ref('');
const isCreator = ref(false);
const nick = ref('');
const myUserId = ref('');
const users = ref<UserInfo[]>([]);
const messages = ref<ChatMessage[]>([]);
const notices = ref<SystemNotice[]>([]);
const draft = ref('');
const composing = ref(false);
const state = ref<ConnectionState>('idle');
const errorText = ref('');
const copyText = ref('');
const showEmoji = ref(false);
const previewImage = ref<PlainPayload | null>(null);
const keyMissing = ref(false);
const inviteMissing = ref(false);
const cryptoUnavailable = ref(false);
const fileInput = ref<HTMLInputElement | null>(null);
const messageList = ref<HTMLElement | null>(null);

let socket: WebSocket | null = null;
let pendingInviteResolver: ((event: ServerEvent) => void) | null = null;

const canJoin = computed(() => {
  const hasRequiredName = !isCreator.value || roomNameInput.value.trim().length > 0;
  return nick.value.trim().length > 0 && hasRequiredName && Boolean(roomKey.value) && Boolean(inviteToken.value) && state.value !== 'connecting';
});
const canSend = computed(() => state.value === 'connected' && Boolean(roomKey.value));
const roomDisplayName = computed(() => formatRoomName(roomName.value));
const onlineCount = computed(() => users.value.length);
const peerCount = computed(() => Math.max(onlineCount.value - 1, 0));
const statusLabel = computed(() => {
  if (state.value === 'connected') return '在线';
  if (state.value === 'connecting') return '连接中';
  if (state.value === 'closed') return '已断开';
  return '未加入';
});

onMounted(() => {
  void bootstrap();
  window.addEventListener('keydown', handleGlobalKeydown);
});

onBeforeUnmount(() => {
  socket?.close();
  window.removeEventListener('keydown', handleGlobalKeydown);
});

function handleGlobalKeydown(event: KeyboardEvent) {
  if (event.key === 'Escape' && previewImage.value) {
    previewImage.value = null;
  }
}

async function bootstrap() {
  if (!browserSupportsCrypto()) {
    cryptoUnavailable.value = true;
    return;
  }

  try {
    const routeRoom = currentRouteRoom();
    if (!routeRoom) {
      const allocatedRoom = await allocateRoom();
      const secret = await generateRoomSecret();
      roomId.value = allocatedRoom.roomId;
      roomSecret.value = secret;
      inviteToken.value = allocatedRoom.inviteToken;
      isCreator.value = true;
      sessionStorage.setItem(creatorStorageKey(allocatedRoom.roomId), '1');
      updateLocation({ includeInvite: true });
      roomKey.value = await importRoomKey(secret);
      return;
    }

    roomId.value = routeRoom;
    isCreator.value = sessionStorage.getItem(creatorStorageKey(routeRoom)) === '1';
    const secret = readHashSecret();
    if (!secret) {
      keyMissing.value = true;
      return;
    }
    roomSecret.value = secret;
    inviteToken.value = readInviteToken();
    if (!inviteToken.value) {
      inviteMissing.value = true;
      updateLocation({ includeInvite: false });
      return;
    }
    updateLocation({ includeInvite: true });
    roomKey.value = await importRoomKey(secret);
  } catch (error) {
    errorText.value = error instanceof Error ? error.message : '初始化失败';
  }
}

async function allocateRoom(): Promise<{ roomId: string; inviteToken: string; expiresAt: number }> {
  const response = await fetch('/api/rooms', { method: 'POST' });
  if (!response.ok) {
    throw new Error('无法分配聊天室');
  }
  return (await response.json()) as { roomId: string; inviteToken: string; expiresAt: number };
}

function currentRouteRoom(): string {
  const match = window.location.pathname.match(/^\/room\/([A-Za-z0-9_-]{8,64})$/);
  return match?.[1] ?? '';
}

function readHashSecret(): string {
  const raw = window.location.hash.replace(/^#/, '');
  if (!raw) return '';
  const params = new URLSearchParams(raw);
  return params.get('key') || raw;
}

function readInviteToken(): string {
  return new URLSearchParams(window.location.search).get('invite') ?? '';
}

function joinRoom() {
  if (!canJoin.value) return;
  const cleanNick = nick.value.trim().slice(0, 24);
  const cleanRoomName = normalizeRoomName(roomNameInput.value);
  nick.value = cleanNick;
  if (isCreator.value) {
    roomName.value = cleanRoomName;
    roomNameInput.value = cleanRoomName;
    document.title = formatRoomName(cleanRoomName);
  }
  errorText.value = '';
  state.value = 'connecting';

  const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
  const url = `${protocol}//${window.location.host}/ws?room=${encodeURIComponent(roomId.value)}&nick=${encodeURIComponent(cleanNick)}&invite=${encodeURIComponent(inviteToken.value)}`;
  socket = new WebSocket(url);

  socket.addEventListener('open', () => {
    state.value = 'connected';
    addNotice('已加入聊天室');
  });
  socket.addEventListener('message', (event) => {
    void handleServerEvent(event.data);
  });
  socket.addEventListener('close', () => {
    state.value = 'closed';
    inviteToken.value = '';
    inviteMissing.value = true;
    updateLocation({ includeInvite: false });
    addNotice('连接已断开');
  });
  socket.addEventListener('error', () => {
    errorText.value = '连接异常，请稍后重试';
  });
}

async function handleServerEvent(raw: string) {
  const event = JSON.parse(raw) as ServerEvent;
  if (event.type === 'welcome') {
    myUserId.value = event.userId ?? '';
    users.value = event.users ?? [];
    inviteToken.value = '';
    inviteMissing.value = false;
    updateLocation({ includeInvite: false });
    if (roomName.value) {
      void sendRoomMetadata();
    }
    return;
  }
  if (event.type === 'user_joined') {
    users.value = event.users ?? users.value;
    if (event.userId !== myUserId.value) addNotice(`${event.nick ?? '新用户'} 加入了聊天室`);
    if (event.userId !== myUserId.value && roomName.value) {
      void sendRoomMetadata();
    }
    return;
  }
  if (event.type === 'user_left') {
    users.value = event.users ?? users.value.filter((user) => user.id !== event.userId);
    if (event.userId !== myUserId.value) addNotice(`${event.nick ?? '用户'} 离开了聊天室`);
    return;
  }
  if (event.type === 'read') {
    applyReadReceipt(event);
    return;
  }
  if (event.type === 'invite_created') {
    pendingInviteResolver?.(event);
    pendingInviteResolver = null;
    return;
  }
  if (event.type === 'error') {
    errorText.value = event.reason ?? '服务端返回错误';
    return;
  }
  if (event.type === 'chat') {
    await receiveChatMessage(event);
  }
}

async function receiveChatMessage(event: ServerEvent) {
  if (!roomKey.value || !event.messageId || !event.iv || !event.ciphertext || !event.senderId) return;
  const self = event.senderId === myUserId.value;
  try {
    const payload = await decryptJSON<PlainPayload>(roomKey.value, {
      iv: event.iv,
      ciphertext: event.ciphertext,
    });
    if (payload.kind === 'room_meta') {
      applyRoomMetadata(payload.roomName);
      return;
    }
    upsertMessage({
      id: event.messageId,
      senderId: event.senderId,
      senderNick: event.senderNick ?? '匿名用户',
      payload,
      sentAt: event.sentAt ?? Date.now(),
      self,
      status: 'sent',
      readBy: findMessage(event.messageId)?.readBy ?? {},
    });
    if (!self) {
      sendReadReceipt(event.messageId);
    }
    await scrollToLatest();
  } catch {
    addNotice('收到一条无法解密的消息');
  }
}

function applyReadReceipt(event: ServerEvent) {
  if (!event.messageId || !event.readerId || event.readerId === myUserId.value) return;
  const target = findMessage(event.messageId);
  if (!target || !target.self) return;
  target.readBy = {
    ...target.readBy,
    [event.readerId]: event.readerNick ?? '匿名用户',
  };
}

async function sendText() {
  const text = draft.value.trim();
  if (!text) return;
  draft.value = '';
  showEmoji.value = false;
  await sendPayload({ kind: 'text', text });
}

function handleEnterKey(event: KeyboardEvent) {
  if (composing.value || event.isComposing || event.keyCode === 229) {
    return;
  }
  event.preventDefault();
  void sendText();
}

async function sendPayload(payload: PlainPayload) {
  if (!socket || socket.readyState !== WebSocket.OPEN || !roomKey.value) {
    errorText.value = '尚未连接聊天室';
    return;
  }
  const id = randomMessageID();
  const optimistic: ChatMessage = {
    id,
    senderId: myUserId.value,
    senderNick: nick.value,
    payload,
    sentAt: Date.now(),
    self: true,
    status: 'sending',
    readBy: {},
  };
  messages.value.push(optimistic);
  await scrollToLatest();

  try {
    const encrypted = await encryptJSON(roomKey.value, payload);
    sendEncrypted(id, encrypted);
    optimistic.status = 'sent';
  } catch {
    optimistic.status = 'failed';
    errorText.value = '消息加密失败';
  }
}

async function sendRoomMetadata() {
  if (!socket || socket.readyState !== WebSocket.OPEN || !roomKey.value || !roomName.value) return;
  try {
    const encrypted = await encryptJSON(roomKey.value, { kind: 'room_meta', roomName: roomName.value });
    sendEncrypted(randomMessageID(), encrypted);
  } catch {
    errorText.value = '聊天室名称加密同步失败';
  }
}

function sendEncrypted(messageId: string, encrypted: EncryptedPayload) {
  socket?.send(
    JSON.stringify({
      type: 'chat',
      messageId,
      iv: encrypted.iv,
      ciphertext: encrypted.ciphertext,
    }),
  );
}

function sendReadReceipt(messageId: string) {
  if (!socket || socket.readyState !== WebSocket.OPEN) return;
  socket.send(JSON.stringify({ type: 'read', messageId }));
}

async function handleFileChange(event: Event) {
  const target = event.target as HTMLInputElement;
  const file = target.files?.[0];
  target.value = '';
  if (!file) return;
  await sendFile(file);
}

async function handlePaste(event: ClipboardEvent) {
  const items = Array.from(event.clipboardData?.items ?? []);
  const imageItem = items.find((item) => item.kind === 'file' && item.type.startsWith('image/'));
  const file = imageItem?.getAsFile();
  if (!file) return;

  event.preventDefault();
  if (!canSend.value) {
    errorText.value = '连接后才能发送粘贴的图片';
    return;
  }
  await sendFile(file);
}

async function sendFile(file: File) {
  if (!file.type.startsWith('image/') && !file.type.startsWith('video/')) {
    errorText.value = '仅支持图片和视频文件';
    return;
  }
  if (file.size > maxFileSize) {
    errorText.value = '文件不能超过 8MB';
    return;
  }

  const dataUrl = await readFileAsDataURL(file);
  await sendPayload({
    kind: file.type.startsWith('image/') ? 'image' : 'video',
    dataUrl,
    fileName: file.name || `pasted-image-${Date.now()}.png`,
    mimeType: file.type,
    size: file.size,
  });
}

function readFileAsDataURL(file: File): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.addEventListener('load', () => resolve(String(reader.result)));
    reader.addEventListener('error', () => reject(reader.error));
    reader.readAsDataURL(file);
  });
}

function appendEmoji(emoji: string) {
  draft.value += emoji;
}

function openImagePreview(payload: PlainPayload) {
  if (payload.kind !== 'image' || !payload.dataUrl) return;
  previewImage.value = payload;
}

async function copyInviteUrl() {
  if (!socket || socket.readyState !== WebSocket.OPEN) {
    errorText.value = '进入聊天室后才能生成邀请链接';
    return;
  }

  copyText.value = '生成中';
  try {
    const event = await requestInviteToken();
    if (!event.inviteToken) throw new Error('服务端未返回邀请链接');
    await navigator.clipboard.writeText(buildInviteUrl(event.inviteToken));
    copyText.value = '已复制';
  } catch (error) {
    errorText.value = error instanceof Error ? error.message : '生成邀请链接失败';
    copyText.value = '';
  }
  window.setTimeout(() => {
    copyText.value = '';
  }, 1800);
}

function requestInviteToken(): Promise<ServerEvent> {
  return new Promise((resolve, reject) => {
    if (!socket || socket.readyState !== WebSocket.OPEN) {
      reject(new Error('WebSocket 未连接'));
      return;
    }
    const resolver = (event: ServerEvent) => {
      window.clearTimeout(timeout);
      pendingInviteResolver = null;
      resolve(event);
    };
    const timeout = window.setTimeout(() => {
      if (pendingInviteResolver === resolver) {
        pendingInviteResolver = null;
      }
      reject(new Error('生成邀请链接超时'));
    }, 5000);

    pendingInviteResolver = resolver;
    socket.send(JSON.stringify({ type: 'create_invite' }));
  });
}

function upsertMessage(message: ChatMessage) {
  const index = messages.value.findIndex((item) => item.id === message.id);
  if (index >= 0) {
    messages.value[index] = { ...messages.value[index], ...message };
    return;
  }
  messages.value.push(message);
}

function findMessage(id: string): ChatMessage | undefined {
  return messages.value.find((message) => message.id === id);
}

function addNotice(text: string) {
  notices.value.push({ id: `${Date.now()}-${Math.random()}`, text, at: Date.now() });
  if (notices.value.length > 20) {
    notices.value.shift();
  }
}

async function scrollToLatest() {
  await nextTick();
  if (messageList.value) {
    messageList.value.scrollTop = messageList.value.scrollHeight;
  }
}

function formatTime(value: number): string {
  return new Intl.DateTimeFormat('zh-CN', {
    hour: '2-digit',
    minute: '2-digit',
  }).format(new Date(value));
}

function fileSizeLabel(size = 0): string {
  if (size < 1024 * 1024) return `${Math.max(1, Math.round(size / 1024))} KB`;
  return `${(size / 1024 / 1024).toFixed(1)} MB`;
}

function linkifyText(text = ''): TextSegment[] {
  const urlPattern = /((?:https?:\/\/|www\.)[^\s<>"']+)/gi;
  const segments: TextSegment[] = [];
  let lastIndex = 0;

  for (const match of text.matchAll(urlPattern)) {
    const rawUrl = match[0];
    const startIndex = match.index ?? 0;
    const trimmedUrl = trimUrlTail(rawUrl);
    const trailingText = rawUrl.slice(trimmedUrl.length);

    if (startIndex > lastIndex) {
      segments.push({ text: text.slice(lastIndex, startIndex) });
    }
    if (trimmedUrl) {
      segments.push({ text: trimmedUrl, href: normalizeUrlHref(trimmedUrl) });
    }
    if (trailingText) {
      segments.push({ text: trailingText });
    }

    lastIndex = startIndex + rawUrl.length;
  }

  if (lastIndex < text.length) {
    segments.push({ text: text.slice(lastIndex) });
  }
  return segments.length > 0 ? segments : [{ text }];
}

function trimUrlTail(value: string): string {
  return value.replace(/[),.!?;:，。！？；：、]+$/u, '');
}

function normalizeUrlHref(value: string): string {
  return value.toLowerCase().startsWith('www.') ? `https://${value}` : value;
}

function readSummary(message: ChatMessage): string {
  if (!message.self) return '';
  const count = Object.keys(message.readBy).length;
  if (peerCount.value === 0) return message.status === 'sending' ? '发送中' : '已发送';
  if (count === 0) return '未读';
  if (count >= peerCount.value) return '全部已读';
  return `已读 ${count}/${peerCount.value}`;
}

function normalizeRoomName(value: string): string {
  const clean = value.trim();
  const withoutSuffix = clean.endsWith(roomNameSuffix) ? clean.slice(0, -roomNameSuffix.length).trim() : clean;
  return withoutSuffix.slice(0, 32);
}

function formatRoomName(value: string): string {
  const clean = normalizeRoomName(value);
  return clean ? `${clean}${roomNameSuffix}` : '临时加密聊天室';
}

function applyRoomMetadata(value?: string) {
  const clean = normalizeRoomName(value ?? '');
  if (!clean || (roomName.value && roomName.value !== clean)) return;
  roomName.value = clean;
  document.title = formatRoomName(clean);
}

function buildInviteUrl(token: string): string {
  if (!roomId.value || !roomSecret.value) {
    return window.location.href;
  }
  return `${window.location.origin}/room/${roomId.value}?invite=${encodeURIComponent(token)}#key=${encodeURIComponent(roomSecret.value)}`;
}

function buildCurrentUrl(options: { includeInvite: boolean }): string {
  if (!roomId.value || !roomSecret.value) {
    return window.location.href;
  }
  const inviteQuery = options.includeInvite && inviteToken.value ? `?invite=${encodeURIComponent(inviteToken.value)}` : '';
  return `${window.location.origin}/room/${roomId.value}${inviteQuery}#key=${encodeURIComponent(roomSecret.value)}`;
}

function updateLocation(options: { includeInvite: boolean }) {
  if (!roomId.value || !roomSecret.value) return;
  history.replaceState(null, '', buildCurrentUrl(options));
}

function creatorStorageKey(id: string): string {
  return `ephemeral-chat.creator.${id}`;
}
</script>

<template>
  <main class="app-shell">
    <section v-if="cryptoUnavailable" class="blocking-state">
      <Lock :size="36" />
      <h1>当前浏览器不支持 WebCrypto</h1>
      <p>请使用最新版 Chrome、Safari、Edge 或 Firefox 打开聊天室。</p>
    </section>

    <section v-else-if="keyMissing" class="blocking-state">
      <Lock :size="36" />
      <h1>缺少房间密钥</h1>
      <p>请让邀请人重新分享完整链接，链接中需要包含 #key。</p>
    </section>

    <section v-else-if="inviteMissing" class="blocking-state">
      <Lock :size="36" />
      <h1>邀请链接已失效</h1>
      <p>这个一次性邀请链接已经被使用、过期或缺失。请让房间内成员重新生成邀请链接。</p>
    </section>

    <template v-else>
      <header class="topbar">
        <div class="brand-block">
          <div class="lock-badge">
            <Lock :size="18" />
          </div>
          <div>
            <h1>{{ roomDisplayName }}</h1>
            <p>房间 {{ roomId || '...' }}</p>
          </div>
        </div>

        <div class="top-actions">
          <div class="status-pill" :class="state">
            <Wifi v-if="state === 'connected'" :size="16" />
            <WifiOff v-else :size="16" />
            <span>{{ statusLabel }}</span>
          </div>
          <button class="icon-button" type="button" title="复制一次性邀请链接" :disabled="state !== 'connected'" @click="copyInviteUrl">
            <Copy :size="18" />
            <span>{{ copyText || '邀请' }}</span>
          </button>
        </div>
      </header>

      <div class="chat-layout">
        <aside class="sidebar" aria-label="在线成员">
          <div class="sidebar-title">
            <Users :size="18" />
            <span>在线成员</span>
            <strong>{{ onlineCount }}</strong>
          </div>
          <ul>
            <li v-for="user in users" :key="user.id">
              <span class="avatar">{{ user.nick.slice(0, 1).toUpperCase() }}</span>
              <span>{{ user.nick }}</span>
              <em v-if="user.id === myUserId">我</em>
            </li>
          </ul>
        </aside>

        <section class="chat-panel">
          <div class="mobile-users">
            <Users :size="16" />
            <span>{{ onlineCount }} 人在线</span>
          </div>

          <div ref="messageList" class="message-list">
            <div v-if="messages.length === 0" class="empty-state">
              <Lock :size="28" />
              <p>消息仅在当前浏览器内存中显示，刷新或离开后不会保留。</p>
            </div>

            <template v-for="notice in notices" :key="notice.id">
              <div class="notice">{{ notice.text }}</div>
            </template>

            <article
              v-for="message in messages"
              :key="message.id"
              class="message-row"
              :class="{ self: message.self }"
            >
              <div class="message-meta">
                <span>{{ message.senderNick }}</span>
                <time>{{ formatTime(message.sentAt) }}</time>
              </div>
              <div class="bubble" :class="message.payload.kind">
                <p v-if="message.payload.kind === 'text'">
                  <template v-for="(segment, index) in linkifyText(message.payload.text)" :key="`${message.id}-${index}`">
                    <a v-if="segment.href" :href="segment.href" target="_blank" rel="noopener noreferrer nofollow">
                      {{ segment.text }}
                    </a>
                    <span v-else>{{ segment.text }}</span>
                  </template>
                </p>
                <figure v-else-if="message.payload.kind === 'image'">
                  <button class="image-preview-trigger" type="button" title="查看大图" @click="openImagePreview(message.payload)">
                    <img :src="message.payload.dataUrl" :alt="message.payload.fileName || '图片消息'" />
                  </button>
                  <figcaption>
                    <ImageIcon :size="14" />
                    <span>{{ message.payload.fileName || '图片' }}</span>
                    <small>{{ fileSizeLabel(message.payload.size) }}</small>
                  </figcaption>
                </figure>
                <figure v-else>
                  <video controls playsinline :src="message.payload.dataUrl"></video>
                  <figcaption>
                    <Video :size="14" />
                    <span>{{ message.payload.fileName || '视频' }}</span>
                    <small>{{ fileSizeLabel(message.payload.size) }}</small>
                  </figcaption>
                </figure>
              </div>
              <div v-if="message.self" class="read-state">
                <CheckCheck :size="14" />
                <span>{{ readSummary(message) }}</span>
              </div>
            </article>
          </div>

          <div v-if="errorText" class="error-line">{{ errorText }}</div>

          <form class="composer" @submit.prevent="sendText">
            <input ref="fileInput" class="sr-only" type="file" accept="image/*,video/*" @change="handleFileChange" />
            <button class="tool-button" type="button" title="发送图片或视频" :disabled="!canSend" @click="fileInput?.click()">
              <Paperclip :size="20" />
            </button>
            <div class="emoji-wrap">
              <button class="tool-button" type="button" title="常用表情" :disabled="!canSend" @click="showEmoji = !showEmoji">
                <Smile :size="20" />
              </button>
              <div v-if="showEmoji" class="emoji-popover">
                <button v-for="emoji in commonEmojis" :key="emoji" type="button" @click="appendEmoji(emoji)">
                  {{ emoji }}
                </button>
              </div>
            </div>
            <textarea
              v-model="draft"
              :disabled="!canSend"
              rows="1"
              placeholder="输入消息"
              @compositionstart="composing = true"
              @compositionend="composing = false"
              @paste="handlePaste"
              @keydown.enter.exact="handleEnterKey"
            ></textarea>
            <button class="send-button" type="submit" :disabled="!canSend || !draft.trim()">
              <Send :size="18" />
              <span>发送</span>
            </button>
          </form>
        </section>
      </div>

      <div v-if="state === 'idle' || state === 'closed'" class="modal-backdrop">
        <form class="join-modal" @submit.prevent="joinRoom">
          <div class="modal-icon"><Lock :size="22" /></div>
          <h2>{{ isCreator ? '创建聊天室' : '输入昵称加入聊天室' }}</h2>
          <p>{{ isCreator ? '输入聊天室名称和昵称后即可开始邀请其他人。' : '昵称只用于当前房间在线展示，不会写入数据库。' }}</p>
          <label v-if="isCreator">
            <span>聊天室名称</span>
            <input v-model="roomNameInput" maxlength="32" autocomplete="off" autofocus placeholder="例如：产品讨论" />
          </label>
          <label>
            <span>昵称</span>
            <input v-model="nick" maxlength="24" autocomplete="off" :autofocus="!isCreator" placeholder="例如：小明" />
          </label>
          <button class="primary-button" type="submit" :disabled="!canJoin">
            进入聊天室
          </button>
        </form>
      </div>

      <div
        v-if="previewImage"
        class="image-preview-backdrop"
        role="dialog"
        aria-modal="true"
        aria-label="图片预览"
        @click.self="previewImage = null"
      >
        <button class="preview-close" type="button" title="关闭预览" @click="previewImage = null">
          <X :size="22" />
        </button>
        <img class="preview-image" :src="previewImage.dataUrl" :alt="previewImage.fileName || '图片预览'" />
      </div>
    </template>
  </main>
</template>
