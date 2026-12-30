<script setup lang="ts">
import { useI18n } from 'vue-i18n'

const { t } = useI18n()
const expiry = defineModel<string | null>('expiry', { required: true })
const cycle = defineModel<'none' | 'monthly' | 'days'>('cycle', { required: true })
const days = defineModel<number | undefined>('days', { required: true })
</script>

<template>
  <el-form-item :label="t('subscriptions.expiryDate')">
    <el-date-picker v-model="expiry" type="date" value-format="YYYY-MM-DD" style="width: 168px"
      popper-class="quota-expiry-popper" :placeholder="t('subscriptions.expiryDatePlaceholder')" :aria-description="t('subscriptions.expiryDateHint')" clearable />
  </el-form-item>
  <el-form-item :label="t('subscriptions.resetCycle')">
    <div class="cycle-fields">
      <el-select v-model="cycle" style="width: 150px" :aria-label="t('subscriptions.resetCycle')">
        <el-option value="none" :label="t('subscriptions.noReset')" />
        <el-option value="monthly" :label="t('subscriptions.monthlyReset')" />
        <el-option value="days" :label="t('subscriptions.daysReset')" />
      </el-select>
      <el-input-number v-if="cycle === 'days'" v-model="days" :min="1" :max="36500" :precision="0"
        :aria-label="t('subscriptions.resetDays')" />
    </div>
  </el-form-item>
</template>

<style scoped>
:global(.quota-expiry-popper .el-picker-panel) {
  background: transparent;
  border: 0;
  box-shadow: none;
}

.cycle-fields {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}
</style>
