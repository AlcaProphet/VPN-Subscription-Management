// base 由后端按当前浏览器入口设置，开发环境和直连使用根路径。
const appPrefix = document.querySelector('base')?.getAttribute('href')?.replace(/\/$/, '') ?? ''

export function appPath(path: string): string {
  return appPrefix + path
}
