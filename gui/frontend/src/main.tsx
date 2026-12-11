import React from 'react'
import {createRoot} from 'react-dom/client'
import './style.css'
import App from './App'
import Spike from './spike'

const container = document.getElementById('root')

const root = createRoot(container!)

// T00 技术验证入口：?spike=1 或构建期 VITE_SPIKE=1 时渲染 spike 页。
// 正式路径（两者都不成立）完全不受影响。
const spike = new URLSearchParams(window.location.search).has('spike') ||
    (import.meta.env.VITE_SPIKE as string | undefined) === '1'

root.render(
    <React.StrictMode>
        {spike ? <Spike/> : <App/>}
    </React.StrictMode>
)
