<script setup>
import { tr } from './i18n/index.js';
import LanguageSelector from './components/LanguageSelector.vue';
defineProps({authEnabled:{type:Boolean,default:false}});

import {
  computed,
  defineAsyncComponent,
  onMounted,
  onUnmounted,
  reactive,
  ref,
} from "vue";
import { api } from "./api/client";
import { normalizeStatus } from './utils/runtime.js';
const Guide = defineAsyncComponent(() => import("./components/Guide.vue"));
import Node from "./components/Node.vue";
import Mapping from "./components/Mapping.vue";
const Settings = defineAsyncComponent(
  () => import("./components/Settings.vue"),
);
const Status=defineAsyncComponent(()=>import("./components/Status.vue"));
import { ElMessage } from "element-plus";

const nodes = ref([]);
const mappings = ref([]);
const status = ref({ uptime_sec: 0, tun_traffic: [], singbox_pids: {} });
const statusError = ref("");
const nodesError = ref("");
const error = computed(() => statusError.value || nodesError.value);
const activeTab = ref("lines");
const helpVisible = ref(false);
const diagnosticsLaunch = ref(null);
const speedResults = reactive({});
function openDiagnostics(kind, id) {
  diagnosticsLaunch.value = kind ? {kind, id} : null;
  helpVisible.value = true;
}
function rememberSpeed(id, result) {
  speedResults[id] = result;
}
const signingOut = ref(false);
async function signOut() {
 if(signingOut.value)return; signingOut.value=true;
 try { await api.logout(); window.dispatchEvent(new Event("s2l-auth-required")); }
 catch(e) { pushToast({type:"err",message:e.message}); }
 finally { signingOut.value=false; }
}
const q = ref("");
let statusTimer;
let nodesTimer;
let disposed = false;

const runningCount = computed(
  () => mappings.value.filter((m) => m.status === "running" && status.value.singbox_pids[m.tun_name] > 0).length,
);
const errCount = computed(
  () => mappings.value.filter((m) => m.status === "error").length,
);

const filteredNodes = computed(() => {
  const s = q.value.trim().toLowerCase();
  if (!s) return nodes.value;
  return nodes.value.filter((n) =>
    [n.name, n.addr, n.id,n.group].join(" ").toLowerCase().includes(s),
  );
});

const filteredMappings = computed(() => {
  const s = q.value.trim().toLowerCase();
  if (!s) return mappings.value;
  const nodeMap = Object.fromEntries(nodes.value.map((n) => [n.id, n.name]));
  return mappings.value.filter((m) =>
    [
      m.tun_name,m.group,
      String(m.table_id),
      m.subnet,
      m.l2tp_user,
      m.status,
      nodeMap[m.node_id],
      m.id,
    ]
      .join(" ")
      .toLowerCase()
      .includes(s),
  );
});

function pushToast({ type = "info", message }) {
  ElMessage({
    type: type === "ok" ? "success" : type === "err" ? "error" : "info",
    message: tr(message),
    duration: 5000,
    showClose: true,
  });
}

function createRefresh(load, apply, error) {
  let controller;
  let pending = false;

  async function run(queue = false) {
    if (disposed) return;
    if (controller) {
      pending ||= queue;
      return;
    }
    controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 12000);
    try {
      const value = await load(controller.signal);
      if (!disposed) {
        apply(value);
        error.value = "";
      }
    } catch (e) {
      if (!disposed) {
        error.value = e.name === "AbortError" ? tr("状态刷新超时，保留上次结果") : e.message;
      }
    } finally {
      clearTimeout(timeout);
      controller = undefined;
      if (pending) {
        pending = false;
        void run();
      }
    }
  }

  return { run, abort: () => controller?.abort() };
}

const statusRefresh = createRefresh(api.status, (value) => {
  status.value = normalizeStatus(value, mappings.value);
  mappings.value = status.value.mappings;
}, statusError);
const nodesRefresh = createRefresh(api.listNodes, (value) => {
  nodes.value = Array.isArray(value) ? value : [];
}, nodesError);

function refresh() {
  void statusRefresh.run(true);
  void nodesRefresh.run(true);
}

function formatUptime(sec) {
  sec = Number(sec) || 0;
  const h = Math.floor(sec / 3600);
  const m = Math.floor((sec % 3600) / 60);
  const s = sec % 60;
  if (h > 0) return `${h}h ${m}m`;
  if (m > 0) return `${m}m ${s}s`;
  return `${s}s`;
}

function durabilityWarning() {
  ElMessage.warning({message: tr("配置已写入，但磁盘同步未确认。请检查存储，避免重复提交。"), duration: 0, showClose: true});
}
onMounted(() => {
  window.addEventListener("s2l-durability-warning", durabilityWarning);
  refresh();
  statusTimer = setInterval(() => { if (!document.hidden) void statusRefresh.run(); }, 5000);
  nodesTimer = setInterval(() => { if (!document.hidden) void nodesRefresh.run(); }, 30000);
});
onUnmounted(() => {
  window.removeEventListener("s2l-durability-warning", durabilityWarning);
  disposed = true;
  clearInterval(statusTimer);
  clearInterval(nodesTimer);
  statusRefresh.abort();
  nodesRefresh.abort();
});
</script>
<template>
  <el-config-provider size="default">
    <div class="page">
      <header class="hero" :class="{compact:activeTab==='settings'}">
        <div>
          <h1>S2L</h1><p class="muted">{{tr('L2TP 出口网关')}}</p>
        </div>
        <div class="toolbar">
          <el-input
            v-if="activeTab === 'lines'"
            v-model="q"
            clearable
            :placeholder='tr("搜索节点、接口或账号")'
            :aria-label='tr("搜索节点或映射")'
          />
          <div class="toolbar-buttons">
            <LanguageSelector persist />
            <el-button @click="openDiagnostics()">{{ tr("诊断与验收") }}</el-button>
            <el-button v-if="authEnabled" class="header-signout" :loading="signingOut" @click="signOut">{{tr("退出登录")}}</el-button>
          </div>
        </div>
      </header>
      <el-row v-if="activeTab==='lines'" :gutter="16" class="stats">
        <el-col :xs="12" :sm="6"
          ><el-card shadow="never"
            ><el-statistic :title='tr("节点")' :value="nodes.length" /></el-card
        ></el-col>
        <el-col :xs="12" :sm="6"
          ><el-card shadow="never"
            ><el-statistic :title='tr("映射")' :value="mappings.length" /></el-card
        ></el-col>
        <el-col :xs="12" :sm="6"
          ><el-card shadow="never"
            ><el-statistic
              :title='tr("运行中")'
              :value="runningCount"
              :value-style="{ color: 'var(--el-color-success)' }" /></el-card
        ></el-col>
        <el-col :xs="12" :sm="6"
          ><el-card shadow="never"
            ><el-statistic
              :title='tr("异常")'
              :value="errCount"
              :value-style="{
                color: errCount ? 'var(--el-color-danger)' : '',
              }" /></el-card
        ></el-col>
      </el-row>
      <el-alert
        v-if="error"
        :title="error"
        type="error"
        show-icon
        :closable="false"
        class="section-gap"
      />
      <el-alert v-if="status.configuration_recovery" :title="tr(status.configuration_recovery)" type="warning" :closable="false" class="section-gap" />
      <section class="workspace">
        <el-tabs v-model="activeTab">
          <el-tab-pane :label='tr("线路管理")' name="lines">
            <section class="content-section"><Mapping
              :nodes="nodes"
              :mappings="filteredMappings"
              :all-mappings="mappings"
               :runtime="status"
              :stale="!!statusError"
              @changed="refresh"
              @toast="pushToast"
            />
            </section><section class="content-section"><Node
              :nodes="filteredNodes"
              :speed-results="speedResults"
              @speed="id => openDiagnostics('speed', id)"
              @forget-speed="id => delete speedResults[id]"
              @changed="refresh"
              @toast="pushToast"
            />
            </section>
          </el-tab-pane>
          <el-tab-pane :label='tr("运行监控")' name="monitoring" lazy>
            <Status @diagnose="id => openDiagnostics('mapping', id)" :active="activeTab === 'monitoring'" :status="status" @changed="refresh" @toast="pushToast" />
          </el-tab-pane>
          <el-tab-pane :label='tr("系统设置")' name="settings" lazy
            ><Settings :active="activeTab === 'settings'" @toast="pushToast" @changed="refresh"
          /></el-tab-pane>
        </el-tabs>
      </section>
      <el-drawer v-model="helpVisible" :title='tr("诊断与验收")' size="min(540px, 100vw)" destroy-on-close
        ><Guide :mappings="mappings" :nodes="nodes" :health="status.upstream_health" :launch="diagnosticsLaunch" @speed-result="rememberSpeed"
      /></el-drawer>
      <footer class="muted"> {{ tr("运行") }} {{ formatUptime(status.uptime_sec) }}
       <span v-if="status.build?.version"> · {{status.build.version}}<span v-if="status.build.revision"> · {{status.build.revision.slice(0,12)}}</span><span v-if="status.build.modified"> {{tr('· 含本地修改')}}</span></span>
      </footer>
    </div>
  </el-config-provider>
</template>
