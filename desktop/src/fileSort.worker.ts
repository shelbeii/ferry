import { fileOrder, type FileOrderRequest } from './fileSort'

self.onmessage = ({ data }: MessageEvent<FileOrderRequest>) => {
  const order = fileOrder(data.entries, data.key, data.dir, data.sizes)
  self.postMessage(order, { transfer: [order.buffer] })
}
