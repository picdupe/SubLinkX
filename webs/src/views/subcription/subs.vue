<script setup lang='ts'>
import { computed, ref, onMounted, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import {getSubs,AddSub,DelSub,UpdateSub,getSubToken} from "@/api/subcription/subs"
import {getTemp} from "@/api/subcription/temp"
import {getNodes} from "@/api/subcription/node"
import { listRelayRoutes, listRelayServers } from "@/api/relay"
import request from "@/utils/request"
import QuotaScheduleFields from './QuotaScheduleFields.vue'
import QrcodeVue from 'qrcode.vue'
import { VueDraggable } from 'vue-draggable-plus'

interface QuotaClient {
  uuid: string
  rename_target?: string
  rename_state?: string
  rename_attempt: number
  rename_error?: string
  expiry_write_pending?: boolean
  expiry_write_attempt?: number
  enable_write_pending?: boolean
  enable_write_attempt?: number
  provision_write_pending?: boolean
  provision_write_attempt?: number
  email: string
  node_name: string
  route_name: string
  relay_route_id: number
  source_uuid?: string
  upload: number
  download: number
}

const quotaUnits = [
  { label: 'B', bytes: 1 },
  { label: 'KiB', bytes: 1024 },
  { label: 'MiB', bytes: 1024 ** 2 },
  { label: 'GiB', bytes: 1024 ** 3 },
  { label: 'TiB', bytes: 1024 ** 4 }
]
const defaultQuotaUnit = 1024 ** 3

const usageUnits = [...quotaUnits, { label: 'PiB', bytes: 1024 ** 5 }, { label: 'EiB', bytes: 1024 ** 6 }].reverse()

function formatUsage(bytes: number) {
  const unit = usageUnits.find(unit => bytes >= unit.bytes) ?? quotaUnits[0]
  const amount = bytes / unit.bytes
  const displayedAmount = Number(amount.toFixed(unit.bytes === 1 ? 0 : 2))
  return `${displayedAmount} ${unit.label}`
}

function quotaBytes(amount: number | undefined, unit: number, minimum: number) {
  const bytes = (amount ?? NaN) * unit
  return Number.isSafeInteger(bytes) && bytes >= minimum ? bytes : undefined
}

const quotaExpiry = ref<string | null>(null)
const quotaNextReset = ref('')
const quotaExpired = ref(false)
const quotaCycle = ref<'none' | 'monthly' | 'days'>('none')
const quotaDays = ref<number>()
const creationExpiry = ref<string | null>(null)
const creationCycle = ref<'none' | 'monthly' | 'days'>('none')
const creationDays = ref<number>()
const quotaVisible = ref(false)
const quotaSubscriptionID = ref(0)
const quotaBusy = ref(false)
const quotaAmount = ref<number | undefined>(0)
const quotaUnit = ref(defaultQuotaUnit)
const quotaExhausted = ref(false)
const quotaRecovering = ref(false)
const quotaProvisioning = ref(false)
const quotaTrafficUnavailable = ref(false)
const quotaRestarts = ref<{ id: number; panel_url: string; state: string; attempt: number; recoverable: boolean }[]>([])
const quotaClients = ref<QuotaClient[]>([])
const quotaUsageSummary = ref<{ total: number; cycle: number } | null>(null)
const quotaRows = computed(() => {
  const summary = quotaUsageSummary.value
  if (!summary) return quotaClients.value
  return [{
    uuid: 'quota-usage-summary',
    isSummary: true,
    upload: summary.total,
    download: 0,
    cycle_usage_bytes: summary.cycle,
  }, ...quotaClients.value]
})
const quotaPath = () => `/api/v1/subcription/${quotaSubscriptionID.value}/quota`

async function loadQuota() {
  const { data } = await request({ url: quotaPath(), method: "get" })
  const total = data.quota.total_bytes
  quotaUnit.value = total === 0 ? defaultQuotaUnit : [...quotaUnits].reverse().find(unit => total % unit.bytes === 0)?.bytes ?? 1
  quotaAmount.value = total / quotaUnit.value
  quotaExpiry.value = data.quota.expiry_date || null
  quotaCycle.value = data.quota.reset_cycle || 'none'
  quotaDays.value = data.quota.reset_days || undefined
  quotaNextReset.value = data.next_reset_local || (data.quota.next_reset_at ? new Date(data.quota.next_reset_at * 1000).toISOString().slice(0, 16).replace('T', ' ') + ' UTC' : '')
  quotaExpired.value = data.quota.expired
  quotaExhausted.value = data.quota.exhausted
  quotaRecovering.value = data.quota.recovering
  quotaProvisioning.value = data.quota.provisioning
  quotaTrafficUnavailable.value = data.quota.traffic_unavailable
  quotaRestarts.value = data.restart_batches || []
  quotaClients.value = data.clients || []
  quotaUsageSummary.value = typeof data.total_usage_bytes === 'number' && typeof data.cycle_usage_bytes === 'number'
    ? { total: data.total_usage_bytes, cycle: data.cycle_usage_bytes }
    : null
}

async function changeQuota(action: () => Promise<unknown>) {
  if (quotaBusy.value) return
  quotaBusy.value = true
  try {
    await action()
    await loadQuota()
  } catch {
    // The request interceptor displays the error.
  } finally {
    quotaBusy.value = false
  }
}

function openQuota(id: number) {
  if (quotaBusy.value) return
  quotaSubscriptionID.value = id
  quotaNextReset.value = ''
  quotaExpired.value = false
  quotaExpiry.value = null
  quotaCycle.value = "none"
  quotaDays.value = undefined
  quotaAmount.value = 0
  quotaUnit.value = defaultQuotaUnit
  quotaExhausted.value = false
  quotaRecovering.value = false
  quotaProvisioning.value = false
  quotaTrafficUnavailable.value = false
  quotaRestarts.value = []
  quotaClients.value = []
  quotaUsageSummary.value = null
  quotaVisible.value = true
  void changeQuota(() => Promise.resolve())
}

function refreshQuota() {
  if (quotaBusy.value) return
  quotaBusy.value = true
  void (async () => {
    try {
      await request({ url: quotaPath() + '/refresh', method: 'post' })
    } catch {
      // The request interceptor displays the panel failure.
    } finally {
      try {
        await loadQuota()
      } catch {
        // The request interceptor displays the status request failure.
      } finally {
        quotaBusy.value = false
      }
    }
  })()
}

watch([quotaVisible, quotaRecovering], ([visible, recovering], _, onCleanup) => {
  if (!visible || !recovering) return
  const timer = setInterval(() => {
    if (!quotaBusy.value) void changeQuota(() => Promise.resolve())
  }, 3000)
  onCleanup(() => clearInterval(timer))
})

async function recoverClientRename(uuid: string, attempt: number, action: 'confirm' | 'retry') {
  if (quotaBusy.value) return
  quotaBusy.value = true
  try {
    await request({ url: `${quotaPath()}/clients/${uuid}/rename/recover`, method: 'post', data: { action, attempt } })
  } catch {
    // The interceptor displays the failure and the refreshed row retains it.
  } finally {
    try {
      await loadQuota()
    } catch {
      // The interceptor displays the status request failure.
    } finally {
      quotaBusy.value = false
    }
  }
}

async function recoverClientExpiry(uuid: string, attempt: number) {
  const path = quotaPath()
  try {
    await ElMessageBox.confirm(t('subscriptions.confirmRetryExpiry'), t('subscriptions.quota'), { type: 'warning' })
  } catch {
    return
  }
  if (path !== quotaPath() || !quotaVisible.value) return
  await changeQuota(() => request({ url: `${path}/clients/${uuid}/expiry/recover`, method: 'post', data: { attempt } }))
}

async function recoverClientEnable(uuid: string, attempt: number) {
  const path = quotaPath()
  try {
    await ElMessageBox.confirm(t('subscriptions.confirmRetryEnable'), t('subscriptions.quota'), { type: 'warning' })
  } catch {
    return
  }
  if (path !== quotaPath() || !quotaVisible.value) return
  await changeQuota(() => request({ url: `${path}/clients/${uuid}/enable/recover`, method: 'post', data: { attempt } }))
}

async function recoverClientProvision(uuid: string, attempt: number) {
  const path = quotaPath()
  try {
    await ElMessageBox.confirm(t('subscriptions.confirmRecoverProvision'), t('subscriptions.quota'), { type: 'warning' })
  } catch {
    return
  }
  if (path !== quotaPath() || !quotaVisible.value) return
  await changeQuota(() => request({ url: `${path}/clients/${uuid}/provision/recover`, method: 'post', data: { attempt } }))
}

async function recoverQuotaRestart(batch: number, attempt: number, action: "confirm" | "retry") {
  const path = quotaPath()
  try {
    await ElMessageBox.confirm(t(action === "confirm" ? "subscriptions.confirmExternalRestart" : "subscriptions.confirmRetryRestart"), t("subscriptions.quota"), { type: "warning" })
  } catch {
    return
  }
  if (path !== quotaPath() || !quotaVisible.value) return
  await changeQuota(() => request({
    url: `${path}/restart/${batch}/recover`, method: "post", data: { action, attempt },
  }))
}

function quotaSchedule(expiry: string | null, cycle: string, days: number | undefined) {
  if (cycle === 'days' && (days === undefined || !Number.isInteger(days) || days < 1 || days > 36500)) {
    ElMessage.warning(t('subscriptions.invalidResetDays'))
    return
  }
  return { expiry_date: expiry || '', reset_cycle: cycle, reset_days: cycle === 'days' ? days : 0 }
}

function saveQuota() {
  const total = quotaBytes(quotaAmount.value, quotaUnit.value, 0)
  if (total === undefined) {
    ElMessage.warning(t('subscriptions.invalidQuota'))
    return
  }
  const schedule = quotaSchedule(quotaExpiry.value, quotaCycle.value, quotaDays.value)
  if (!schedule) return
  void changeQuota(() => request({
    url: quotaPath(), method: "put", data: { total_bytes: total, schedule },
  }))
}

interface Sub {
  managed_usage?: boolean
  usage_pending?: boolean
  ID: number;
  Name: string;
  CreateDate: string;
  Config: Config;
  Nodes: Node[];
  RelayRoutes?: RelayRoute[];
  SubLogs:SubLogs[];
}
interface RelayRoute {
  ID: number;
  name: string;
  relay_server_id: number;
  landing_node_id: number;
  enabled: boolean;
  publish_enabled: boolean;
  listen_address: string;
  listen_port: number;
}
interface RelayServer {
  ID: number;
  name: string;
  public_host: string;
  enabled: boolean;
}
interface Node {
  ID: number;
  Name: string;
  Link: string;
  CreateDate: string;
  managed?: boolean;
}
interface Config {
  clash: string;
  surge:string;
  udp: boolean;
  cert: boolean;
  support_x25519mlkem768: boolean;
}
interface SubLogs {
  date: string;
  name: string;
  count: number;
  address: string;
}
interface Temp {
  file: string;
  text: string;
  CreateDate: string;
}
const { t } = useI18n()
const tableData = ref<Sub[]>([])
const Clash = ref('')
const Surge = ref('')
const subMode = ref<'add' | 'edit'>('add')
const subTitle = computed(() => t(subMode.value === 'add' ? 'subscriptions.addTitle' : 'subscriptions.editTitle'))
const manageUsage = ref(false)
const alreadyManaged = ref(false)
const usagePending = ref(false)
const usageStatusLoading = ref(false)
const creationKey = ref('')
const pendingCreationKey = 'sublinkx.pendingSubscriptionCreation'
const hasPendingCreation = ref(false)
function newCreationKey() {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), byte => byte.toString(16).padStart(2, '0')).join('')
}
const savingSubscription = ref(false)
const creationQuotaAmount = ref<number>()
const creationQuotaUnit = ref(defaultQuotaUnit)
const Subname = ref('')
const oldSubname = ref('')
const dialogVisible = ref(false)
let editRequestVersion = 0
let editStatusRequest: AbortController | undefined
watch(dialogVisible, (visible) => {
  if (!visible) {
    editRequestVersion++
    editStatusRequest?.abort()
  }
}, { flush: 'sync' })
const table = ref()
const NodesList = ref<Node[]>([])
const relayRouteList = ref<RelayRoute[]>([])
const relayServerList = ref<RelayServer[]>([])
// The picker controls route matching. The final original-node list can be
// edited independently; removing a picker selection removes dependent relays.
const selectedSourceNodeIDs = ref<number[]>([])
const selectedOutputNodeIDs = ref<number[]>([])
const previousSourceNodeIDs = ref<number[]>([])
const selectedRelayRouteIDs = ref<number[]>([])
const selectedNodeIDs = computed(() => new Set(selectedSourceNodeIDs.value))
const canManageUsage = computed(() => {
  const direct = selectedOutputNodeIDs.value.map(id => NodesList.value.find(node => node.ID === id))
  const relay = selectedRelayRouteIDs.value.map(id => {
    const route = relayRouteList.value.find(item => Number(item.ID) === Number(id))
    return NodesList.value.find(node => Number(node.ID) === Number(route?.landing_node_id))
  })
  const selected = [...direct, ...relay]
  return selected.length > 0 && selected.every(node => node?.managed === true)
})
const canConfigureRealityKem = computed(() => NodesList.value.some((item) => {
  const includedByOriginal = selectedOutputNodeIDs.value.includes(item.ID)
  const includedByRelay = selectedRelayRouteIDs.value.some((routeID) => {
    const route = relayRouteList.value.find((candidate) => Number(candidate.ID) === Number(routeID))
    return Number(route?.landing_node_id) === Number(item.ID)
  })
  if (!includedByOriginal && !includedByRelay) return false
  try {
    const uri = new URL(item.Link.trim())
    return uri.protocol === 'vless:' && uri.searchParams.get('security')?.toLowerCase() === 'reality'
  } catch {
    return /^vless:\/\//i.test(item.Link) && /(?:\?|&)security=reality(?:&|#|$)/i.test(item.Link)
  }
}))
const availableRelayRoutes = computed(() => {
  const enabledServers = new Set(relayServerList.value.filter((item) => item.enabled).map((item) => item.ID))
  return relayRouteList.value.filter((item) =>
    item.enabled && item.publish_enabled && enabledServers.has(item.relay_server_id) && selectedNodeIDs.value.has(item.landing_node_id)
  )
})
const selectableRelayRoutes = computed(() => {
  const selectedIDs = new Set(selectedRelayRouteIDs.value)
  const routes = new Map<number, RelayRoute>()
  for (const route of availableRelayRoutes.value) routes.set(route.ID, route)
  for (const route of relayRouteList.value) {
    if (selectedIDs.has(route.ID)) routes.set(route.ID, route)
  }
  return [...routes.values()]
})
const selectedRelayRoutes = computed(() => selectedRelayRouteIDs.value
  .map((id) => relayRouteList.value.find((route) => Number(route.ID) === Number(id)))
  .filter((route): route is RelayRoute => Boolean(route)))
watch(canConfigureRealityKem, (canConfigure) => {
  if (!canConfigure) {
    checkList.value = checkList.value.filter((item) => item !== 'support_x25519mlkem768')
  }
}, { flush: 'post' })
function relayRouteLabel(route: RelayRoute) {
  const server = relayServerList.value.find((item) => item.ID === route.relay_server_id)
  return `${route.name} — ${server?.name || `#${route.relay_server_id}`} (${server?.public_host || t('subscriptions.unknownEndpoint')}:${route.listen_port})`
}
function relayNodeName(route: RelayRoute) {
  const landingNode = NodesList.value.find((item) => item.ID === route.landing_node_id)
  return `${landingNode?.Name || `#${route.landing_node_id}`} | ${route.name}`.trim()
}
function removeRelayRoute(routeID: number) {
  const route = relayRouteList.value.find((item) => Number(item.ID) === Number(routeID))
  selectedRelayRouteIDs.value = selectedRelayRouteIDs.value.filter((id) => Number(id) !== Number(routeID))
  if (route) pruneUnusedOriginalSelections([route.landing_node_id])
}
function removeRelayRoutesForOriginalNodes(nodeIDs: number[]) {
  selectedRelayRouteIDs.value = selectedRelayRouteIDs.value.filter((routeID) => {
    const route = relayRouteList.value.find((item) => item.ID === routeID)
    return !route || !nodeIDs.includes(route.landing_node_id)
  })
}
function removeOriginalNode(nodeID: number) {
  selectedOutputNodeIDs.value = selectedOutputNodeIDs.value.filter((id) => id !== nodeID)
  pruneUnusedOriginalSelections([nodeID])
}
function pruneUnusedOriginalSelections(nodeIDs: number[]) {
  const unusedIDs = nodeIDs.filter((id) =>
    !selectedOutputNodeIDs.value.includes(id) &&
    !selectedRelayRoutes.value.some((route) => route.landing_node_id === id)
  )
  if (unusedIDs.length === 0) return
  selectedSourceNodeIDs.value = selectedSourceNodeIDs.value.filter((id) => !unusedIDs.includes(id))
  previousSourceNodeIDs.value = previousSourceNodeIDs.value.filter((id) => !unusedIDs.includes(id))
}
function syncSelectedOriginalNodes(nodeIDs: number[]) {
  const addedIDs = nodeIDs.filter((id) => !previousSourceNodeIDs.value.includes(id))
  const removedIDs = previousSourceNodeIDs.value.filter((id) => !nodeIDs.includes(id))
  selectedOutputNodeIDs.value = [
    ...selectedOutputNodeIDs.value.filter((id) => !removedIDs.includes(id)),
    ...addedIDs.filter((id) => !selectedOutputNodeIDs.value.includes(id)),
  ]
  removeRelayRoutesForOriginalNodes(removedIDs)
  previousSourceNodeIDs.value = [...nodeIDs]
}
const checkList = ref<string[]>([]) // 配置列表
const iplogsdialog = ref(false)
const IplogsList = ref<SubLogs[]>([])
const qrcode = ref('')
const templist = ref<Temp[]>([])
async function getsubs() {
  const {data} = await getSubs();
    tableData.value = data
}
async function gettemps() {
    const {data} = await getTemp();
    templist.value = data
    console.log(templist.value);
}
onMounted(() => {
    getsubs()
    gettemps()
})
onMounted(async() => {
    const {data} = await getNodes();
    NodesList.value = data
})
onMounted(async () => {
  const [routesResult, serversResult] = await Promise.all([listRelayRoutes(), listRelayServers()])
  relayRouteList.value = routesResult.data || []
  relayServerList.value = serversResult.data || []
})


async function cancelPendingCreation() {
  if (savingSubscription.value) return
  const key = creationKey.value
  try {
    await ElMessageBox.confirm(t('subscriptions.cancelPendingCreationPrompt'), t('subscriptions.cancelPendingCreation'), { type: 'warning' })
  } catch {
    return
  }
  if (savingSubscription.value || key !== creationKey.value) return
  savingSubscription.value = true
  try {
    await request({ url: '/api/v1/subcription/creation-cancel', method: 'post', data: { key } })
    sessionStorage.removeItem(pendingCreationKey)
    hasPendingCreation.value = false
    creationKey.value = newCreationKey()
  } catch {
    // The request interceptor displays the error.
  } finally {
    savingSubscription.value = false
  }
}

const addSubs = async ()=>{
  if (savingSubscription.value || usageStatusLoading.value || usagePending.value) return
  const enableUsage = manageUsage.value && !alreadyManaged.value
  if (enableUsage && !canManageUsage.value) {
    ElMessage.warning(t('subscriptions.managedNodesRequired'))
    return
  }
  const total = quotaBytes(creationQuotaAmount.value, creationQuotaUnit.value, 1)
  if (enableUsage && total === undefined) {
    ElMessage.warning(t('subscriptions.invalidQuota'))
    return
  }
  const editorVersion = editRequestVersion
  const schedule = enableUsage ? quotaSchedule(creationExpiry.value, creationCycle.value, creationDays.value) : undefined
  if (enableUsage && !schedule) return
  savingSubscription.value = true
  try {
    const config = JSON.stringify({
    "clash": Clash.value.trim(),
    "surge": Surge.value.trim(),
    "udp": checkList.value.includes('udp') ? true :  false,
    "cert": checkList.value.includes('cert') ? true :  false,
    "support_x25519mlkem768": canConfigureRealityKem.value && checkList.value.includes('support_x25519mlkem768')

  })
  if (subMode.value === 'add') {
    sessionStorage.setItem(pendingCreationKey, creationKey.value)
    hasPendingCreation.value = true
    await AddSub({
      config: config,
      name: Subname.value.trim(),
      creation_key: creationKey.value,
      xpanel_usage: enableUsage ? JSON.stringify({ total_bytes: total, schedule }) : '',
      node_ids: JSON.stringify(selectedOutputNodeIDs.value),
      relay_routes: selectedRelayRouteIDs.value.join(',')
    })
    sessionStorage.removeItem(pendingCreationKey)
    hasPendingCreation.value = false
    getsubs()
    ElMessage.success(t('subscriptions.addSuccess'));
  }else{
    await UpdateSub({
      xpanel_usage: enableUsage ? JSON.stringify({ total_bytes: total, schedule }) : '',
      config: config,
      name: Subname.value.trim(),
      node_ids: JSON.stringify(selectedOutputNodeIDs.value),
      relay_routes: selectedRelayRouteIDs.value.join(','),
      oldname: oldSubname.value
    })
    getsubs()
    ElMessage.success(t('subscriptions.updateSuccess'));
  }

    if (editorVersion === editRequestVersion) dialogVisible.value = false
  } finally {
    savingSubscription.value = false
  }
}

const multipleSelection = ref<Sub[]>([])
const handleSelectionChange = (val: Sub[]) => {
  multipleSelection.value = val
  
}
const selectAll = () => {
  tableData.value.forEach(row => {
            table.value.toggleRowSelection(row, true)
        })
}
// IP记录
const handleIplogs = (row: any) => {
  iplogsdialog.value = true
  nextTick(() => {
    tableData.value.forEach((item) => {
    if (item.ID === row.ID) {
      IplogsList.value = item.SubLogs
    }
  })
  
  })
}

const toggleSelection = () => {
  table.value.clearSelection()
}

const handleAddSub = async ()=>{
  if (savingSubscription.value) return
  const pendingKey = sessionStorage.getItem(pendingCreationKey)
  hasPendingCreation.value = !!pendingKey
  if (pendingKey) {
    savingSubscription.value = true
    try {
      const { data } = await request({
        url: "/api/v1/subcription/creation-status",
        method: "get",
        params: { key: pendingKey },
      })
      if (data.created) {
        sessionStorage.removeItem(pendingCreationKey)
        await getsubs()
        ElMessage.success(t('subscriptions.recoveredCreation'))
        return
      }
    } catch {
      return
    } finally {
      savingSubscription.value = false
    }
  }
  creationKey.value = pendingKey || newCreationKey()
  subMode.value = 'add'
  manageUsage.value = false
  alreadyManaged.value = false
  usagePending.value = false
  usageStatusLoading.value = false
  creationExpiry.value = null
  creationCycle.value = "none"
  creationDays.value = undefined
  creationQuotaAmount.value = undefined
  creationQuotaUnit.value = defaultQuotaUnit
  Subname.value = ''
  oldSubname.value = ''
  checkList.value = []
  Clash.value = './template/clash.yaml'
  Surge.value = './template/surge.conf'
  dialogVisible.value = true
  selectedSourceNodeIDs.value = []
  previousSourceNodeIDs.value = []
  selectedOutputNodeIDs.value = []
  selectedRelayRouteIDs.value = []
}

const handleEdit = async (id: number) => {
  for (let i = 0; i < tableData.value.length; i++) {
    if (tableData.value[i].ID === id) {
      const row = tableData.value[i]
      function toConfig(value: string | Config): Config {
        if (typeof value === 'string') {
          return JSON.parse(value) as Config;
        } else {
          return value as Config;
        }
      }
      const config = toConfig(tableData.value[i].Config);
      checkList.value = []
      subMode.value = 'edit'
      Subname.value = tableData.value[i].Name
      oldSubname.value = Subname.value
      alreadyManaged.value = row.managed_usage === true
      usagePending.value = row.usage_pending === true
      usageStatusLoading.value = true
      manageUsage.value = alreadyManaged.value || usagePending.value
      creationExpiry.value = null
      creationCycle.value = "none"
      creationDays.value = undefined
      creationQuotaAmount.value = undefined
      creationQuotaUnit.value = defaultQuotaUnit
      if (config.udp)  {
        checkList.value.push('udp')
      }
      if (config.cert)  {
        checkList.value.push('cert')
      }
      if (config.support_x25519mlkem768) {
        checkList.value.push('support_x25519mlkem768')
      }
      Clash.value = config.clash
      Surge.value = config.surge
      dialogVisible.value = true
      selectedOutputNodeIDs.value = (row.Nodes || []).map((item) => item.ID)
      const selectedRoutes = tableData.value[i].RelayRoutes || []
      const relayLandingNodeIDs = selectedRoutes.map((route) => route.landing_node_id)
      selectedSourceNodeIDs.value = [...new Set([...selectedOutputNodeIDs.value, ...relayLandingNodeIDs])]
      previousSourceNodeIDs.value = [...selectedSourceNodeIDs.value]
      selectedRelayRouteIDs.value = selectedRoutes.map((item) => item.ID)
      {
        editStatusRequest?.abort()
        const controller = new AbortController()
        editStatusRequest = controller
        const requestVersion = ++editRequestVersion
        const sameEditor = () => dialogVisible.value && subMode.value === 'edit' && editRequestVersion === requestVersion
        try {
          const { data } = await request({ url: `/api/v1/subcription/${row.ID}/quota`, method: 'get', signal: controller.signal })
          if (!sameEditor()) return
          alreadyManaged.value = (data.clients || []).some((client: { inbound_id?: number; source_uuid?: string }) => Number(client.inbound_id) > 0 && Boolean(client.source_uuid))
          usagePending.value = data.usage_pending === true || data.quota?.provisioning === true
          manageUsage.value = alreadyManaged.value || usagePending.value
        } catch {
          if (sameEditor()) dialogVisible.value = false
        } finally {
          if (sameEditor()) usageStatusLoading.value = false
        }
      }
      return
    }
  }
}
const handleDel = (row:any) => {
  ElMessageBox.confirm(
    t('subscriptions.deletePrompt', { name: row.Name }),
    t('common.deletePrompt'),
    {
      confirmButtonText: t('common.confirm'),
      cancelButtonText: t('common.cancel'),
      type: 'warning',
    }
  ).then(async () => {
      await DelSub({
        id: row.ID
      })
      getsubs()
      ElMessage({
        type: 'success',
        message: t('subscriptions.deleteSuccess'),
      })
      
    })
}

const selectDel = () => {
  if (multipleSelection.value.length === 0) {
      return
  }
  ElMessageBox.confirm(
    t('subscriptions.deleteSelectedPrompt'),
    t('common.deletePrompt'),
    {
      confirmButtonText: t('common.confirm'),
      cancelButtonText: t('common.cancel'),
      type: 'warning',
    }
  ).then( () => {
    for (let i = 0; i < multipleSelection.value.length; i++) {
       DelSub({
        id: multipleSelection.value[i].ID
      })
        tableData.value = tableData.value.filter((item) => item.ID !== multipleSelection.value[i].ID)
      }
      ElMessage({
        type: 'success',
        message: t('subscriptions.deleteSuccess'),
      })
      
      
    })

}
// 分页显示
const currentPage = ref(1);
const pageSize = ref(10);
const handleSizeChange = (val: number) => {
  pageSize.value = val;
  // console.log(`每页 ${val} 条`);
}

const handleCurrentChange = (val: number) => {
  currentPage.value = val;
}
// 表格数据静态化
const currentTableData = computed(() => {
  const start = (currentPage.value - 1) * pageSize.value;
  const end = start + pageSize.value;
  return tableData.value.slice(start, end);
});

const formatDateTime = (value: string) => {
  const match = value?.match(/^(\d{4}-\d{2}-\d{2})[T ](\d{2}:\d{2}:\d{2})/);
  return match ? `${match[1]} ${match[2]}` : value;
};

// 复制链接
const copyUrl = (url: string) => {
  const textarea = document.createElement('textarea');
  textarea.value = url;
  document.body.appendChild(textarea);
  textarea.select();
  try {
    const successful = document.execCommand('copy');
    const msg = successful ? 'success' : 'warning';
    const message = successful ? t('subscriptions.copySuccess') : t('subscriptions.copyFailed');
    ElMessage({
      type: msg,
      message,
    });
  } catch (err) {
    ElMessage({
      type: 'warning',
      message: t('subscriptions.copyFailed'),
    });
  } finally {
    document.body.removeChild(textarea);
  }
};

const copyInfo = (row: any) => {
  copyUrl(row.Link)
}
const handleBase64 = (text: string) => {
  return  window.btoa(unescape(encodeURIComponent(text)));
}
const ClientDiaLog = ref(false)
const ClientList = ['v2ray','clash','surge'] // 客户端列表
const ClientUrls = ref<Record<string, string>>({})
const ClientUrl = ref('')
const handleClient = async (row: unknown) => {
  if (!row || typeof row !== 'object' || !('ID' in row) || typeof row.ID !== 'number') return
  try {
    const { data } = await getSubToken(row.ID)
    const token = data.token as string
    if (!token) throw new Error('Missing subscription token')
  const serverAddress = import.meta.env.DEV && import.meta.env.VITE_APP_API_URL
    ? import.meta.env.VITE_APP_API_URL.replace(/\/+$/, '')
    : window.location.origin;
  ClientDiaLog.value = true
  ClientUrl.value = `${serverAddress}/c/?token=${encodeURIComponent(token)}`
  ClientList.forEach((item:string) => {
    ClientUrls.value[item]=`${serverAddress}/c/?token=${encodeURIComponent(token)}`
  })
  } catch (error) {
    if (error !== 'cancel' && error !== 'close') throw error
  }
}

const Qrdialog = ref(false)
const QrTitle = ref('')
const handleQrcode = (url:string,title:string)=>{
  Qrdialog.value = true
  qrcode.value = url 
  QrTitle.value = title
}
const OpenUrl = (url:string) => {
  window.open(url)
}
const clientradio = ref('1')



</script>

<template>
  <el-dialog v-model="quotaVisible" :title="t('subscriptions.quota')" width="min(840px, 94vw)">
    <el-form label-position="top" :disabled="quotaBusy">
      <div class="quota-settings-row">
        <el-form-item :label="t('subscriptions.totalQuotaBytes')">
          <el-input-number v-model="quotaAmount" :min="0" :max="Math.floor(Number.MAX_SAFE_INTEGER / quotaUnit)" :precision="0" />
          <el-select v-model="quotaUnit" style="width: 100px" :aria-label="t('subscriptions.quotaUnit')">
            <el-option v-for="unit in quotaUnits" :key="unit.bytes" :label="unit.label" :value="unit.bytes" />
          </el-select>
        </el-form-item>
        <QuotaScheduleFields v-model:expiry="quotaExpiry" v-model:cycle="quotaCycle" v-model:days="quotaDays" />
      </div>
      <el-alert v-if="quotaProvisioning" :title="t('subscriptions.xPanelProvisioning')" type="info" :closable="false" />
      <div v-for="batch in quotaRestarts" :key="batch.id">
        <el-alert :title="t(batch.state === 'sending' ? 'subscriptions.xrayRestartUnconfirmed' : 'subscriptions.xrayRestartPending')" :description="batch.panel_url" type="warning" :closable="false" />
        <template v-if="batch.recoverable">
          <el-button @click="recoverQuotaRestart(batch.id, batch.attempt, 'confirm')">{{ t('subscriptions.resumeRestartConfirmation') }}</el-button>
          <el-button type="warning" @click="recoverQuotaRestart(batch.id, batch.attempt, 'retry')">{{ t('subscriptions.retryXrayRestart') }}</el-button>
        </template>
      </div>
      <p v-if="quotaNextReset">{{ t('subscriptions.nextReset', { date: quotaNextReset }) }}</p>
      <el-alert v-if="quotaExpired" :title="t('subscriptions.subscriptionExpired')" type="warning" :closable="false" />
      <el-alert v-else-if="quotaRecovering" :title="t('subscriptions.quotaRecovering')" type="info" :closable="false" />
      <el-alert v-else-if="quotaExhausted" :title="t(quotaTrafficUnavailable ? 'subscriptions.quotaTrafficUnavailable' : 'subscriptions.quotaExhausted')"  type="warning" :closable="false" />
      <el-table :key="quotaCycle === 'none' ? 'cumulative-only' : 'with-cycle'" class="quota-client-table" :data="quotaRows" row-key="uuid">
        <el-table-column :label="t('subscriptions.client')" min-width="230">
          <template #default="{ row }">
            <template v-if="row.isSummary">{{ t('subscriptions.usageSummary') }}</template>
            <template v-else-if="row.source_uuid">
              <div>{{ row.node_name || row.source_uuid }} · {{ row.relay_route_id ? `Relay (${row.route_name || ('#' + row.relay_route_id)})` : 'Direct' }}</div>
              <div class="quota-client-identifier">{{ row.email }}</div>
              <div v-if="row.expiry_write_pending">
                <div>{{ t('subscriptions.expiryWritePending') }}</div>
                <el-button link type="warning" @click="recoverClientExpiry(row.uuid, row.expiry_write_attempt)">{{ t('subscriptions.retryExpiryWrite') }}</el-button>
              </div>
              <div v-if="row.enable_write_pending">
                <div>{{ t('subscriptions.enableWritePending') }}</div>
                <el-button link type="warning" @click="recoverClientEnable(row.uuid, row.enable_write_attempt)">{{ t('subscriptions.recoverEnableWrite') }}</el-button>
              </div>
              <div v-if="row.provision_write_pending">
                <div>{{ t('subscriptions.provisionWritePending') }}</div>
                <el-button link type="warning" @click="recoverClientProvision(row.uuid, row.provision_write_attempt)">{{ t('subscriptions.recoverProvisionWrite') }}</el-button>
              </div>
              <div v-if="row.rename_target" class="quota-client-rename">
                <div>{{ t('subscriptions.renameTarget', { target: row.rename_target }) }}</div>
                <div v-if="row.rename_error">{{ row.rename_error }}</div>
                <el-button v-if="row.rename_state !== 'ready'" link type="primary" @click="recoverClientRename(row.uuid, row.rename_attempt, 'confirm')">{{ t('subscriptions.confirmRename') }}</el-button>
                <el-button v-if="row.rename_state === 'rejected'" link type="warning" @click="recoverClientRename(row.uuid, row.rename_attempt, 'retry')">{{ t('subscriptions.retryRejectedRename') }}</el-button>
              </div>
            </template>
            <template v-else>{{ row.email }}</template>
          </template>
        </el-table-column>
        <el-table-column v-if="quotaCycle !== 'none'" :label="t('subscriptions.cycleTraffic')" width="120" class-name="quota-usage-cell" align="center">
          <template #default="{ row }">{{ formatUsage(row.cycle_usage_bytes ?? 0) }}</template>
        </el-table-column>
        <el-table-column :label="t('subscriptions.totalTraffic')" width="120" class-name="quota-usage-cell" align="center">
          <template #default="{ row }">{{ formatUsage(row.upload + row.download) }}</template>
        </el-table-column>
      </el-table>
    </el-form>
    <template #footer>
      <el-button :disabled="quotaBusy" @click="refreshQuota">{{ t('subscriptions.refreshUsage') }}</el-button>
      <el-button type="primary" :disabled="quotaBusy" @click="saveQuota">{{ t('common.confirm') }}</el-button>
    </template>
  </el-dialog>
  <div class="management-page">
    <el-dialog
      v-model="Qrdialog"
      width="300px"
      style="text-align: center"
      :title="QrTitle"
      :show-close="false"
      :close-on-click-modal="true"
    >
      <div
        class="subscription-qrcode"
      >
        <qrcode-vue
          class="subscription-qrcode-image"
          :value="qrcode"
          :size="200"
          level="H"
          role="button"
          tabindex="0"
          :aria-label="t('subscriptions.qrCopyHint')"
          :title="t('subscriptions.qrCopyHint')"
          @click.stop="copyUrl(qrcode)"
          @keydown.enter.prevent="copyUrl(qrcode)"
          @keydown.space.prevent="copyUrl(qrcode)"
        />
      </div>
      <el-input
        :model-value="qrcode"
        readonly
      >
      </el-input>
      <el-button @click="copyUrl(qrcode)">{{ t('common.copy') }}</el-button>
      <el-button @click="OpenUrl(qrcode)">{{ t('common.open') }}</el-button>
    </el-dialog>

    <el-dialog v-model="ClientDiaLog" :title="t('subscriptions.clientTitle')" style="text-align: center" width="min(560px, 94vw)">
      <el-row>
        <el-col>
        <el-tag type="success" size="large">{{ t('subscriptions.autoDetect') }}</el-tag>
        <el-button @click="handleQrcode(ClientUrl,t('subscriptions.autoDetect'))">{{ t('subscriptions.qrCode') }}</el-button>
      </el-col>
        <el-col v-for="(item,index) in ClientUrls" style="margin-bottom:10px;">
          <el-tag type="success" size="large">{{index}}</el-tag>
          <el-button @click="handleQrcode(`${item}&client=${index}`,index)">{{ t('subscriptions.qrCode') }}</el-button>
        </el-col>
        </el-row>
    </el-dialog>
    
    <el-dialog v-model="iplogsdialog" :title="t('subscriptions.accessLog')" width="min(1000px, 94vw)" draggable>
      <el-table class="access-log-table" :data="IplogsList" max-height="65vh" style="width: 100%">
        <el-table-column prop="IP" label="Ip" min-width="210" />
        <el-table-column prop="Count" :label="t('subscriptions.totalVisits')" min-width="150" />
        <el-table-column prop="Addr" :label="t('subscriptions.source')" min-width="220" />
        <el-table-column prop="Date" :label="t('subscriptions.recentTime')" min-width="230" />
      </el-table>
    </el-dialog>
    <el-dialog
    v-model="dialogVisible"
    :title="subTitle"
    width="min(820px, 94vw)"
  >
  <el-input v-model="Subname" :placeholder="t('subscriptions.namePlaceholder')" />
  <div>
    <el-switch v-model="manageUsage" :disabled="alreadyManaged || usagePending || usageStatusLoading || (!manageUsage && !canManageUsage)" :active-text="t('subscriptions.manageUsage')" />
    <el-alert v-if="usagePending" :title="t('subscriptions.xPanelProvisioning')" type="info" :closable="false" />
    <el-form v-if="manageUsage && !alreadyManaged && !usagePending" label-position="top">
      <div class="quota-settings-row">
        <el-form-item :label="t('subscriptions.managedTotalBytes')">
          <el-input-number v-model="creationQuotaAmount" :min="1" :max="Math.floor(Number.MAX_SAFE_INTEGER / creationQuotaUnit)" :precision="0" />
          <el-select v-model="creationQuotaUnit" style="width: 100px" :aria-label="t('subscriptions.quotaUnit')">
            <el-option v-for="unit in quotaUnits" :key="unit.bytes" :label="unit.label" :value="unit.bytes" />
          </el-select>
        </el-form-item>
        <QuotaScheduleFields v-model:expiry="creationExpiry" v-model:cycle="creationCycle" v-model:days="creationDays" />
      </div>
    </el-form>
  </div>
  
  <el-row >
  <el-tag type="primary">{{ t('subscriptions.templateSelect', { client: 'Clash' }) }}</el-tag>
  <el-radio-group v-model="clientradio" class="ml-4">
      <el-radio value="1">{{ t('subscriptions.local') }}</el-radio>
      <el-radio value="2">{{ t('subscriptions.url') }}</el-radio>
    </el-radio-group>
  <el-select v-model="Clash" :placeholder="t('subscriptions.templateFile')"  v-if="clientradio === '1'">
    <el-option v-for="template in templist" :key="template.file" :label="template.file" :value="'./template/'+template.file" />
  </el-select>
  <el-input v-model="Clash" :placeholder="t('subscriptions.templateFile')"  v-else />
</el-row>
<el-row >
  <el-tag type="primary">{{ t('subscriptions.templateSelect', { client: 'Surge' }) }}</el-tag>
  <el-radio-group v-model="clientradio" class="ml-4">
      <el-radio value="1">{{ t('subscriptions.local') }}</el-radio>
      <el-radio value="2">{{ t('subscriptions.url') }}</el-radio>
    </el-radio-group>
  <el-select v-model="Surge" :placeholder="t('subscriptions.templateFile')"  v-if="clientradio === '1'">
    <el-option v-for="template in templist" :key="template.file" :label="template.file" :value="'./template/'+template.file" />
  </el-select>
  <el-input v-model="Surge" :placeholder="t('subscriptions.templateFile')"  v-else />
</el-row>

  <el-row class="force-options-row">
    <el-tag type="primary">{{ t('subscriptions.forceOptions') }}</el-tag>
  <el-checkbox-group v-model="checkList" class="force-options-group">
    <el-checkbox :value="'udp'">udp</el-checkbox>
    <el-checkbox :value="'cert'">{{ t('subscriptions.skipCertificate') }}</el-checkbox>
    <el-checkbox v-if="canConfigureRealityKem" :value="'support_x25519mlkem768'">{{ t('subscriptions.realityKem') }}</el-checkbox>
  </el-checkbox-group>
</el-row>
  <div class="m-4">
    <p>{{ t('subscriptions.chooseNodes') }}</p>
    <el-select
      v-model="selectedSourceNodeIDs"
      multiple
      @change="syncSelectedOriginalNodes"
      :placeholder="t('subscriptions.chooseNodePlaceholder')"
      style="width: 100%"
    >
      <el-option
        v-for="item in NodesList"
        :key="item.ID"
        :label="item.Name"
        :value="item.ID"
      />
    </el-select>
    <p>{{ t('subscriptions.selectedNodes') }}</p>
    <VueDraggable v-model="selectedOutputNodeIDs" :animation="150" ghost-class="ghost">
      <div v-for="(nodeID, index) in selectedOutputNodeIDs" :key="nodeID" class="draggable-item">
        <span class="draggable-item-name"><span class="row-number">{{ index + 1 }}.</span> {{ NodesList.find((node) => node.ID === nodeID)?.Name || nodeID }}</span>
        <el-tag type="info" closable style="display: contents" @close="removeOriginalNode(nodeID)"></el-tag>
      </div>
    </VueDraggable>

    <p>{{ t('subscriptions.chooseRelayRoutes') }}</p>
    <el-select
      v-model="selectedRelayRouteIDs"
      multiple
      :placeholder="t('subscriptions.relayPlaceholder')"
      style="width: 100%"
    >
      <el-option
        v-for="route in selectableRelayRoutes"
        :key="route.ID"
        :label="relayRouteLabel(route)"
        :value="route.ID"
      />
    </el-select>
    <p>{{ t('subscriptions.selectedRelayNodes') }}</p>
    <div v-for="(route, index) in selectedRelayRoutes" :key="route.ID" class="draggable-item relay-derived-item">
      <span class="draggable-item-name"><span class="row-number">{{ index + 1 }}.</span> {{ relayNodeName(route) }}</span>
      <el-tag type="info" closable style="display: contents" @close="removeRelayRoute(route.ID)"></el-tag>
    </div>

  </div>
    <template #footer>
      <div class="dialog-footer">
        <el-button @click="dialogVisible = false">{{ t('common.close') }}</el-button>
        <el-button v-if="subMode === 'add' && hasPendingCreation" :disabled="savingSubscription" @click="cancelPendingCreation">{{ t('subscriptions.cancelPendingCreation') }}</el-button>
        <el-button type="primary" :loading="savingSubscription" :disabled="usagePending || usageStatusLoading" @click="addSubs">{{ t('common.confirm') }}</el-button>
      </div>
    </template>
  </el-dialog>
    <el-card class="management-card" shadow="never">
    <div class="management-toolbar">
      <el-button type="primary" @click="handleAddSub">{{ t('subscriptions.addTitle') }}</el-button>
    </div>

      <el-table ref="table"
      :data="currentTableData" 
      :fit="true"
      style="width: 100%" 
      stripe
      @selection-change="handleSelectionChange" 
      row-key="ID" 
      :tree-props="{children: 'Nodes'}"
      >
    <el-table-column type="selection" fixed prop="ID" label="id"  />
    <el-table-column prop="Name" :label="t('subscriptions.nameNode')" min-width="180">
    <template #default="{row}">
      <el-tag :type="!row.Nodes ? 'success' : 'primary'" >{{row.Name}}</el-tag>
        </template>
    </el-table-column>
    <el-table-column :label="t('subscriptions.link')" min-width="180">
      <template #default="{ row }">
        <el-link v-if="row.Nodes" type="primary" size="small" @click="handleClient(row)">{{ t('subscriptions.client') }}</el-link>
        <el-tooltip v-else :content="row.Link" placement="top" :show-after="350" popper-class="subscription-link-tooltip">
          <span class="subscription-link-text">{{ row.Link }}</span>
        </el-tooltip>
      </template>
    </el-table-column>

    <el-table-column prop="CreatedAt" :label="t('subscriptions.createdAt')" min-width="165" sortable>
      <template #default="{ row }">{{ formatDateTime(row.CreatedAt) }}</template>
    </el-table-column>
    <el-table-column :label="t('subscriptions.actions')" fixed="right" width="210" align="center">
      <template #default="scope">
        <div v-if="scope.row.Nodes">
          <div class="subscription-row-actions">
            <el-button link type="primary" size="small" @click="openQuota(scope.row.ID)">{{ t('subscriptions.quota') }}</el-button>
            <el-button link type="primary" size="small" @click="handleIplogs(scope.row)">{{ t('subscriptions.logs') }}</el-button>
            <el-button link type="primary" size="small" @click="handleEdit(scope.row.ID)">{{ t('common.edit') }}</el-button>
            <el-button link type="primary" size="small" @click="handleDel(scope.row)">{{ t('common.delete') }}</el-button>
          </div>
        </div>
        <div v-else>
          <el-button link type="primary" size="small" @click="copyInfo(scope.row)">{{ t('common.copy') }}</el-button>
        </div>

      </template>
    </el-table-column>
  </el-table>
  <div class="management-actions">
    <el-button type="info" @click="selectAll()">{{ t('common.selectAll') }}</el-button>
    <el-button type="warning" @click="toggleSelection()">{{ t('common.clearSelection') }}</el-button>
    <el-button type="danger" @click="selectDel">{{ t('common.deleteSelected') }}</el-button>
  </div>
  <div class="management-footer">
  <el-pagination
  @size-change="handleSizeChange"
  @current-change="handleCurrentChange"
  :current-page="currentPage"
  :page-size="pageSize"
  layout="total, sizes, prev, pager, next, jumper"
  :page-sizes="[10, 20, 30, 40]"
  :total="tableData.length">
</el-pagination>
  </div>

    </el-card>
  </div>
</template>

<style scoped>
.access-log-table {
  border: 1px solid var(--el-table-border-color, var(--el-border-color-lighter));
  border-radius: var(--app-radius);
  overflow: hidden;
}

.access-log-table :deep(.el-table__inner-wrapper::before) {
  display: none;
}

.access-log-table :deep(.el-table__body tr:last-child > td.el-table__cell) {
  border-bottom: 0;
}

.quota-client-table :deep(td.quota-usage-cell .cell) {
  white-space: nowrap;
}

.quota-client-table :deep(.cell) {
  padding-inline: 16px;
}

.quota-settings-row {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  column-gap: 16px;
}

.quota-settings-row :deep(.el-select__wrapper) {
  min-height: 40px;
}

.quota-settings-row :deep(.el-input-number) {
  width: 140px;
}

.subscription-link-text {
  display: block;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.quota-client-identifier {
  color: var(--el-text-color-secondary);
  font-size: 12px;
  overflow-wrap: anywhere;
}

.quota-client-rename {
  color: var(--el-color-warning);
  overflow-wrap: anywhere;
}

.subscription-qrcode {
  display: flex;
  justify-content: center;
  margin-bottom: 12px;
}

.subscription-qrcode :deep(.subscription-qrcode-image) {
  cursor: pointer;
}

.force-options-row {
  align-items: center;
  gap: 8px;
}

.force-options-group {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  margin: 0;
}

.el-input{
  margin-bottom: 10px;
}
.el-tag{
  margin: 5px;
}
/**拖拽样式 */
.draggable-item {
  padding: 8px 10px;
  margin-bottom: 5px;
  background-color: #f0f2f5;
  border: 1px solid #dcdfe6;
  border-radius: var(--app-radius);
  display: flex;
  align-items: center;
  cursor: grab;
}

.draggable-item:hover {
  background-color: #e6e8eb;
}

.draggable-item-name {
  flex: 1;
  min-width: 0;
}

.ghost {
  opacity: 0.5;
  background: #c8ebfb;
}

.row-number {
  margin-right: 10px;
  font-weight: bold;
}

.subscription-row-actions {
  display: flex;
  align-items: center;
  justify-content: center;
  flex-wrap: wrap;
  gap: 4px 10px;
}

.subscription-row-actions :deep(.el-button + .el-button) {
  margin-left: 0;
}
</style>

<style>
.subscription-link-tooltip {
  max-width: min(560px, 85vw);
  overflow-wrap: anywhere;
}
</style>
