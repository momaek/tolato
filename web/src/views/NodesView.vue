<script setup lang="ts">
import { ref, computed, onMounted } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRoute, useRouter } from 'vue-router'
import { Plus, Search, Copy, Check, Terminal as TerminalIcon, Eye, Pencil, Rows3, LayoutGrid } from 'lucide-vue-next'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Badge } from '@/components/ui/badge'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import NodeCard from '@/components/nodes/NodeCard.vue'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from '@/components/ui/dialog'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { useNodesStore } from '@/stores/nodes'
import type { CreateNodeResponse, NodeListItem, GroupItem } from '@/types/api'
import { getNodeGroups } from '@/services/api'
import { useAppStore } from '@/stores/app'
import { DEFAULT_DOWNLOAD_PROXY, normalizeDownloadProxy, withDownloadProxy } from '@/lib/installCommand'

const { t } = useI18n()
const route = useRoute()
const router = useRouter()
const nodesStore = useNodesStore()

// Terminal opens in a new browser tab so users can keep the node list in
// view, work in multiple terminals at once, and not lose state when they
// navigate elsewhere. Token rides along via localStorage; the SPA's auth
// guard auto-routes the new tab into /nodes/:id/terminal.
const appStore = useAppStore()

// Node groups, for the enrolment dialog. Only admins can read them, and only
// admins see the dialog, so a member's request never fires.
const nodeGroups = ref<GroupItem[]>([])
const nodeGroupId = ref('')

onMounted(() => {
  if (!appStore.isAdmin) return
  getNodeGroups()
    .then((g) => (nodeGroups.value = g))
    .catch(() => {}) // the picker just stays hidden
})

// The server stamps each node with the caller's effective level. The UI only
// reflects it — an absent level means viewer-or-less, so actions stay hidden.
function canOperate(node: NodeListItem) {
  return node.my_level === 'operator' || node.my_level === 'manager'
}
function canManage(node: NodeListItem) {
  return node.my_level === 'manager'
}

function openTerminal(nodeId: string) {
  const href = router.resolve(`/nodes/${nodeId}/terminal`).href
  window.open(href, '_blank', 'noopener')
}

const searchQuery = ref('')
const statusFilter = ref('all')
const dialogOpen = ref(false)

const VIEW_STORAGE_KEY = 'tolato.nodes.viewMode'
type ViewMode = 'table' | 'card'
const viewMode = ref<ViewMode>(
  (localStorage.getItem(VIEW_STORAGE_KEY) as ViewMode) || 'card'
)
function setViewMode(mode: ViewMode) {
  viewMode.value = mode
  localStorage.setItem(VIEW_STORAGE_KEY, mode)
}
const nodeAlias = ref('')
const createdNode = ref<CreateNodeResponse | null>(null)
const addingNode = ref(false)
const copied = ref(false)

// Inline alias editing state — only one row in edit mode at a time.
const editingId = ref<string | null>(null)
const editingDraft = ref('')
const aliasSaving = ref(false)

function flagEmoji(code?: string): string {
  if (!code || code.length !== 2) return ''
  const A = 0x1f1e6
  const c0 = code.toUpperCase().charCodeAt(0)
  const c1 = code.toUpperCase().charCodeAt(1)
  if (c0 < 65 || c0 > 90 || c1 < 65 || c1 > 90) return ''
  return String.fromCodePoint(A + c0 - 65, A + c1 - 65)
}

function startEditAlias(id: string, current?: string) {
  editingId.value = id
  editingDraft.value = current ?? ''
}

async function commitAlias() {
  if (!editingId.value) return
  const id = editingId.value
  const next = editingDraft.value.trim()
  const node = nodesStore.nodes.find((n) => n.id === id)
  if (node && (node.alias ?? '') === next) {
    editingId.value = null
    return
  }
  aliasSaving.value = true
  try {
    await nodesStore.renameNode(id, next)
    editingId.value = null
  } catch {
    alert(t('nodes.aliasSaveFailed'))
  } finally {
    aliasSaving.value = false
  }
}

function cancelEditAlias() {
  editingId.value = null
  editingDraft.value = ''
}

onMounted(() => {
  nodesStore.fetchNodes()
  // The home checklist's "Add node" lands here with ?add=1. Drop the query so
  // a reload or a back-navigation doesn't pop the dialog again.
  if (route.query.add && appStore.isAdmin) {
    dialogOpen.value = true
    router.replace({ query: {} })
  }
})

const filteredNodes = computed(() => {
  let result = nodesStore.nodes
  if (searchQuery.value) {
    const q = searchQuery.value.toLowerCase()
    result = result.filter(
      (n) =>
        n.name.toLowerCase().includes(q) ||
        n.ip.toLowerCase().includes(q) ||
        (n.alias && n.alias.toLowerCase().includes(q))
    )
  }
  if (statusFilter.value !== 'all') {
    result = result.filter((n) => n.status === statusFilter.value)
  }
  return result
})

async function handleAddNode() {
  addingNode.value = true
  try {
    const res = await nodesStore.addNode({
      alias: nodeAlias.value || undefined,
      node_group_id: nodeGroupId.value || undefined,
    })
    createdNode.value = res
  } catch {
    // TODO: toast
  } finally {
    addingNode.value = false
  }
}

// Optional GitHub proxy for the install script and agent, for servers that can't reach
// GitHub (or this server's own mirror) at a usable speed.
const useProxy = ref(false)
const proxyInput = ref('')
const proxyUrl = computed(() => normalizeDownloadProxy(proxyInput.value))
const proxyInvalid = computed(() => useProxy.value && !proxyUrl.value)

const installCmd = computed(() => {
  const cmd = createdNode.value?.install_cmd ?? ''
  return useProxy.value && proxyUrl.value ? withDownloadProxy(cmd, proxyUrl.value) : cmd
})

async function copyInstallCmd() {
  if (!installCmd.value || proxyInvalid.value) return
  await navigator.clipboard.writeText(installCmd.value)
  copied.value = true
  setTimeout(() => {
    copied.value = false
  }, 2000)
}

function resetDialog() {
  nodeAlias.value = ''
  createdNode.value = null
  copied.value = false
  useProxy.value = false
  proxyInput.value = ''
}

function formatPercent(val?: number) {
  if (val === undefined || val === null) return '-'
  return `${val.toFixed(1)}%`
}

// "1C/2G/40G" — falls back to "-" when the agent hasn't reported specs yet
// (e.g. legacy nodes registered before this field landed).
function formatSpec(cores?: number, memMB?: number, diskGB?: number) {
  if (!cores && !memMB && !diskGB) return '-'
  const parts: string[] = []
  if (cores) parts.push(`${cores}C`)
  if (memMB) {
    parts.push(memMB >= 1024 ? `${(memMB / 1024).toFixed(memMB % 1024 === 0 ? 0 : 1)}G` : `${memMB}M`)
  }
  if (diskGB) parts.push(`${diskGB}G`)
  return parts.join(' / ')
}

function formatTime(iso?: string) {
  if (!iso) return '-'
  const d = new Date(iso)
  return d.toLocaleString()
}

async function handleDeleteNode(id: string) {
  if (!confirm(t('nodes.confirmRemove'))) return
  try {
    await nodesStore.removeNode(id)
  } catch {
    // TODO: toast
  }
}
</script>

<template>
  <div class="flex h-full flex-col" style="background-color: var(--background)">
    <!-- Header -->
    <div class="flex items-center gap-3 border-b px-6 py-4">
      <h1 class="text-lg font-semibold">{{ $t('nodes.title') }}</h1>
      <Badge variant="secondary">{{ nodesStore.nodes.length }}</Badge>
      <div class="flex-1" />
      <div class="relative w-64">
        <Search class="absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2" style="color: var(--muted-foreground)" />
        <Input
          v-model="searchQuery"
          :placeholder="$t('nodes.searchPlaceholder')"
          class="pl-9"
        />
      </div>
      <Select v-model="statusFilter">
        <SelectTrigger class="w-[130px]">
          <SelectValue :placeholder="$t('common.status')" />
        </SelectTrigger>
        <SelectContent>
          <SelectItem value="all">{{ $t('common.allStatus') }}</SelectItem>
          <SelectItem value="online">{{ $t('common.online') }}</SelectItem>
          <SelectItem value="offline">{{ $t('common.offline') }}</SelectItem>
        </SelectContent>
      </Select>
      <div
        class="inline-flex items-center rounded-md border p-0.5"
        style="border-color: var(--border)"
      >
        <Button
          variant="ghost"
          size="icon"
          class="h-7 w-7"
          :class="viewMode === 'card' ? 'bg-secondary' : ''"
          :title="$t('nodes.viewCard')"
          @click="setViewMode('card')"
        >
          <LayoutGrid class="h-4 w-4" />
        </Button>
        <Button
          variant="ghost"
          size="icon"
          class="h-7 w-7"
          :class="viewMode === 'table' ? 'bg-secondary' : ''"
          :title="$t('nodes.viewTable')"
          @click="setViewMode('table')"
        >
          <Rows3 class="h-4 w-4" />
        </Button>
      </div>
      <Dialog v-if="appStore.isAdmin" v-model:open="dialogOpen" @update:open="resetDialog">
        <DialogTrigger as-child>
          <Button>
            <Plus class="mr-2 h-4 w-4" />
            {{ $t('nodes.addNode') }}
          </Button>
        </DialogTrigger>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{{ $t('nodes.addNode') }}</DialogTitle>
            <DialogDescription>
              {{ $t('nodes.addNodeDesc') }}
            </DialogDescription>
          </DialogHeader>

          <template v-if="!createdNode">
            <div class="space-y-4 py-4">
              <Input v-model="nodeAlias" :placeholder="$t('nodes.aliasPlaceholder')" />
              <div v-if="nodeGroups.length > 0">
                <label class="text-sm font-medium">{{ $t('nodes.enrolIntoGroup') }}</label>
                <Select v-model="nodeGroupId">
                  <SelectTrigger class="mt-1.5">
                    <SelectValue :placeholder="$t('nodes.noGroup')" />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="">{{ $t('nodes.noGroup') }}</SelectItem>
                    <SelectItem v-for="g in nodeGroups" :key="g.id" :value="g.id">
                      {{ g.name }}
                    </SelectItem>
                  </SelectContent>
                </Select>
                <p class="mt-1.5 text-xs" style="color: var(--muted-foreground)">
                  {{ $t('nodes.enrolIntoGroupHelp') }}
                </p>
              </div>
            </div>
            <DialogFooter>
              <Button :disabled="addingNode" @click="handleAddNode">
                {{ addingNode ? $t('nodes.creating') : $t('nodes.generateCommand') }}
              </Button>
            </DialogFooter>
          </template>

          <template v-else>
            <div class="space-y-4 py-4">
              <p class="text-sm" style="color: var(--muted-foreground)">
                {{ $t('nodes.installInstruction') }}
              </p>
              <div
                class="relative rounded-lg p-3 font-mono text-sm"
                style="background-color: var(--secondary)"
              >
                <code class="block whitespace-pre-wrap break-all">{{ installCmd }}</code>
                <Button
                  variant="ghost"
                  size="icon"
                  class="absolute right-2 top-2 h-7 w-7"
                  :disabled="proxyInvalid"
                  @click="copyInstallCmd"
                >
                  <Check v-if="copied" class="h-4 w-4" style="color: var(--color-success-foreground)" />
                  <Copy v-else class="h-4 w-4" />
                </Button>
              </div>
              <div class="space-y-2">
                <label class="flex w-fit cursor-pointer items-center gap-2 text-sm">
                  <input v-model="useProxy" type="checkbox" />
                  {{ $t('nodes.useDownloadProxy') }}
                </label>
                <template v-if="useProxy">
                  <Input
                    v-model="proxyInput"
                    :placeholder="DEFAULT_DOWNLOAD_PROXY"
                    :aria-label="$t('nodes.downloadProxyAddress')"
                    :aria-invalid="proxyInvalid"
                  />
                  <p
                    class="text-xs"
                    :style="{ color: proxyInvalid ? 'var(--destructive)' : 'var(--muted-foreground)' }"
                  >
                    {{ proxyInvalid
                      ? $t('nodes.downloadProxyInvalid')
                      : $t('nodes.downloadProxyHelp', { proxy: DEFAULT_DOWNLOAD_PROXY }) }}
                  </p>
                </template>
              </div>
              <p class="text-xs" style="color: var(--muted-foreground)">
                {{ createdNode.token_expiry
                  ? $t('nodes.tokenExpires', { expiry: createdNode.token_expiry })
                  : $t('nodes.tokenNeverExpires') }}
              </p>
            </div>
            <DialogFooter>
              <Button variant="secondary" @click="dialogOpen = false">{{ $t('common.done') }}</Button>
            </DialogFooter>
          </template>
        </DialogContent>
      </Dialog>
    </div>

    <!-- Table -->
    <div v-if="viewMode === 'table'" class="flex-1 overflow-auto px-6 py-4">
      <Table class="mb-3">
        <TableHeader>
          <TableRow>
            <TableHead>{{ $t('common.name') }}</TableHead>
            <TableHead>{{ $t('nodes.ip') }}</TableHead>
            <TableHead>{{ $t('nodes.region') }}</TableHead>
            <TableHead>{{ $t('common.status') }}</TableHead>
            <TableHead>{{ $t('nodes.os') }}</TableHead>
            <TableHead>{{ $t('nodes.spec') }}</TableHead>
            <TableHead>{{ $t('nodes.cpu') }}</TableHead>
            <TableHead>{{ $t('nodes.memory') }}</TableHead>
            <TableHead>{{ $t('nodes.disk') }}</TableHead>
            <TableHead>{{ $t('nodes.lastHeartbeat') }}</TableHead>
            <TableHead class="w-[180px] text-right">{{ $t('common.actions') }}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          <TableRow v-for="node in filteredNodes" :key="node.id" class="group">
            <TableCell class="font-medium">
              <div v-if="editingId === node.id" class="flex items-center gap-1">
                <input
                  v-model="editingDraft"
                  :disabled="aliasSaving"
                  autofocus
                  class="border-input h-7 w-44 rounded-md border bg-transparent px-2 text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
                  @keydown.enter.prevent="commitAlias"
                  @keydown.esc.prevent="cancelEditAlias"
                  @blur="commitAlias"
                  @vue:mounted="(vnode: any) => { vnode.el?.focus(); vnode.el?.select() }"
                />
              </div>
              <div v-else class="flex items-center gap-1">
                <span>{{ node.alias || node.name }}</span>
                <Button
                  variant="ghost"
                  size="icon"
                  class="h-6 w-6 opacity-0 group-hover:opacity-100"
                  :title="$t('nodes.editAlias')"
                  @click="startEditAlias(node.id, node.alias)"
                >
                  <Pencil class="h-3.5 w-3.5" />
                </Button>
              </div>
            </TableCell>
            <TableCell class="font-mono text-sm">{{ node.ip }}</TableCell>
            <TableCell>
              <div v-if="node.country_code" class="flex flex-col leading-tight">
                <span class="text-sm">
                  <span class="mr-1">{{ flagEmoji(node.country_code) }}</span>
                  {{ node.city || node.country_code }}
                </span>
                <span v-if="node.asn" class="text-xs" style="color: var(--muted-foreground)">
                  {{ node.asn }}
                </span>
              </div>
              <span v-else style="color: var(--muted-foreground)">-</span>
            </TableCell>
            <TableCell>
              <Badge
                :style="{
                  backgroundColor: node.status === 'online' ? 'var(--color-success)' : 'var(--color-error)',
                  color: node.status === 'online' ? 'var(--color-success-foreground)' : 'var(--color-error-foreground)',
                }"
              >
                {{ node.status === 'online' ? $t('common.online') : $t('common.offline') }}
              </Badge>
            </TableCell>
            <TableCell>{{ node.os || '-' }}</TableCell>
            <TableCell class="font-mono text-xs tabular-nums">{{ formatSpec(node.cpu_cores, node.memory_total_mb, node.disk_total_gb) }}</TableCell>
            <TableCell>{{ formatPercent(node.cpu) }}</TableCell>
            <TableCell>{{ formatPercent(node.memory) }}</TableCell>
            <TableCell>{{ formatPercent(node.disk) }}</TableCell>
            <TableCell>{{ formatTime(node.last_heartbeat) }}</TableCell>
            <TableCell>
              <div class="flex items-center justify-end gap-1">
                <Button
                  v-if="canOperate(node)"
                  variant="ghost"
                  size="icon"
                  :title="$t('nodes.openTerminal')"
                  :disabled="node.status !== 'online'"
                  @click="openTerminal(node.id)"
                >
                  <TerminalIcon class="h-4 w-4" />
                </Button>
                <Button
                  variant="ghost"
                  size="icon"
                  :title="$t('nodes.viewDetail')"
                  @click="router.push(`/nodes/${node.id}`)"
                >
                  <Eye class="h-4 w-4" />
                </Button>
                <Button
                  v-if="canManage(node)"
                  variant="ghost"
                  size="sm"
                  class="text-destructive"
                  @click="handleDeleteNode(node.id)"
                >
                  {{ $t('common.remove') }}
                </Button>
              </div>
            </TableCell>
          </TableRow>
          <TableRow v-if="filteredNodes.length === 0">
            <TableCell :colspan="11" class="py-8 text-center" style="color: var(--muted-foreground)">
              {{ nodesStore.loading ? $t('common.loading') : $t('nodes.noNodes') }}
            </TableCell>
          </TableRow>
        </TableBody>
      </Table>

      <p class="px-1 text-xs" style="color: var(--muted-foreground)">
        {{ $t('nodes.geoipAttribution') }}
        <a
          href="https://www.maxmind.com"
          target="_blank"
          rel="noopener"
          class="underline underline-offset-2 hover:text-foreground"
        >MaxMind GeoLite2</a>
        ·
        <a
          href="https://github.com/P3TERX/GeoLite.mmdb"
          target="_blank"
          rel="noopener"
          class="underline underline-offset-2 hover:text-foreground"
        >P3TERX/GeoLite.mmdb</a>
      </p>
    </div>

    <!-- Card grid -->
    <div v-else class="flex-1 overflow-auto px-6 py-4">
      <div
        v-if="filteredNodes.length === 0"
        class="py-12 text-center text-sm"
        style="color: var(--muted-foreground)"
      >
        {{ nodesStore.loading ? $t('common.loading') : $t('nodes.noNodes') }}
      </div>
      <div
        v-else
        class="grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-3 2xl:grid-cols-4"
      >
        <NodeCard
          v-for="node in filteredNodes"
          :key="node.id"
          :node="node"
          :editing="editingId === node.id"
          :editing-draft="editingDraft"
          :alias-saving="aliasSaving"
          @start-edit="startEditAlias(node.id, node.alias)"
          @commit-edit="commitAlias"
          @cancel-edit="cancelEditAlias"
          @update:editing-draft="(v) => editingDraft = v"
          @open-terminal="openTerminal(node.id)"
          @view-detail="router.push(`/nodes/${node.id}`)"
          @remove="handleDeleteNode(node.id)"
        />
      </div>

      <p class="mt-4 px-1 text-xs" style="color: var(--muted-foreground)">
        {{ $t('nodes.geoipAttribution') }}
        <a
          href="https://www.maxmind.com"
          target="_blank"
          rel="noopener"
          class="underline underline-offset-2 hover:text-foreground"
        >MaxMind GeoLite2</a>
        ·
        <a
          href="https://github.com/P3TERX/GeoLite.mmdb"
          target="_blank"
          rel="noopener"
          class="underline underline-offset-2 hover:text-foreground"
        >P3TERX/GeoLite.mmdb</a>
      </p>
    </div>
  </div>
</template>
