<script setup>
import { computed } from "vue";
import { tr } from "../i18n/index.js";
import { healthLabels } from "../utils/health.js";

const props = defineProps({ state: String });
const label = computed(() => {
  switch (props.state) {
    case "error": return tr("操作失败");
    case "stopped": return tr("已停止");
    case "pending":
    case "dormant": return tr("等待启动");
    case "stale": return tr("监控数据已过期");
    case "healthy": return tr("运行中");
    default: return healthLabels[props.state] || tr("未确认");
  }
});
const type = computed(() => {
  if (props.state === "healthy") return "success";
  if (["error", "unavailable", "circuit-open"].includes(props.state)) return "danger";
  if (["checking", "pending", "stopped"].includes(props.state)) return "info";
  return "warning";
});
</script>

<template>
  <el-tag :type="type">{{ label }}</el-tag>
</template>
