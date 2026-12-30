// Drag-overlay state machine for the file browser drop zone.
//
// Why a counter at all: dragenter/dragleave bubble from every
// child element, so a boolean flickers as the pointer crosses
// rows. The counter balances enters against leaves.
//
// Why so many resets: in the desktop window the drop itself is
// consumed by the native layer (shell onFileDrop delivers real
// paths) and the DOM drop/dragleave pair may never fire — the
// counter then stays positive and the pale-green overlay covers
// the listing forever (2026-12-29真机截图: 松开、选完文件夹后
// 遮罩不消失). Every path that ends a drag without a DOM drop
// must reset explicitly: native drop, target-picker confirm /
// cancel, window blur, tab hidden, Escape, mount/folder switch.
export interface DragOverlayState {
  count: number
  over: boolean
}

export const dragOverlayIdle: DragOverlayState = { count: 0, over: false }

export type DragOverlayEvent =
  | 'enter'
  | 'leave'
  | 'drop' // DOM drop
  | 'nativeDrop' // shell onFileDrop (DOM drop may not fire)
  | 'pickerDone' // target picker confirmed or cancelled
  | 'blur' // window lost focus mid-drag
  | 'hidden' // tab/page hidden
  | 'escape'
  | 'navigate' // mount or folder switch

export function dragOverlayReduce(
  state: DragOverlayState,
  event: DragOverlayEvent,
): DragOverlayState {
  switch (event) {
    case 'enter': {
      const count = state.count + 1
      return { count, over: true }
    }
    case 'leave': {
      const count = Math.max(0, state.count - 1)
      return { count, over: count > 0 }
    }
    default:
      // drop / nativeDrop / pickerDone / blur / hidden /
      // escape / navigate all end the drag unconditionally:
      // a stale positive count must never keep the overlay up.
      return dragOverlayIdle
  }
}
