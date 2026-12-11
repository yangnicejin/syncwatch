package com.syncwatch.app

import android.content.Context
import android.content.pm.ActivityInfo

/**
 * 平板判定的**唯一来源**（v1.0 / P0-A1 / P0-A2）。
 *
 * 为什么把这三件事收在一个 object 里：
 *  - 判据只有一个：`smallestScreenWidthDp >= 600`。折叠屏展开/合上、系统分屏、外接显示器
 *    都会改变这个值，任何一处自己写 `screenWidthDp >= 600` 之类都会和它漂移；
 *  - 方向规则只有一个：手机全屏才横屏，平板**恒横屏**（Q1：不提供竖屏入口）。
 *    平板用 `SENSOR_LANDSCAPE` 而不是 `LANDSCAPE`：用户可以倒着放在支架上，
 *    SENSOR 允许左右两个横向体位跟随重力，仍禁止竖屏；
 *  - 平板专用的尺寸常量也放这里，避免数字散落在 Activity 里。
 */
object TabletUi {

    /** 平板判定阈值：Material 的 sw600dp 分界 */
    const val MIN_SMALLEST_WIDTH_DP = 600

    /** 播放页视频区最小宽度（P1-1 窄平板兜底用） */
    const val VIDEO_STAGE_MIN_WIDTH_DP = 320

    /** 宽度不足时侧栏回退值 */
    const val VIDEO_STAGE_NARROW_SIDE_DP = 300

    /** 判定当前是否平板。读的是 resources.configuration，onConfigurationChanged 后依然有效。 */
    fun isTablet(ctx: Context): Boolean =
        ctx.resources.configuration.smallestScreenWidthDp >= MIN_SMALLEST_WIDTH_DP

    /**
     * 唯一的方向规则：
     *  平板 → 恒横屏（跟随重力左右翻转）
     *  手机 → 全屏横屏，其余竖屏（与 v0.6.2 逐项一致，不改变手机行为）
     */
    fun preferredOrientation(tablet: Boolean, fullscreen: Boolean): Int = when {
        tablet -> ActivityInfo.SCREEN_ORIENTATION_SENSOR_LANDSCAPE
        fullscreen -> ActivityInfo.SCREEN_ORIENTATION_LANDSCAPE
        else -> ActivityInfo.SCREEN_ORIENTATION_PORTRAIT
    }

    /**
     * 只在目标方向与当前不同时才赋值。
     * 折叠屏展开瞬间可能连续收到两个 configuration 回调，重复赋值会让画面抖一下。
     */
    fun applyOrientation(activity: android.app.Activity, tablet: Boolean, fullscreen: Boolean) {
        val target = preferredOrientation(tablet, fullscreen)
        if (activity.requestedOrientation != target) {
            activity.requestedOrientation = target
        }
    }
}
