import Icon from '@ant-design/icons-vue'
import { defineComponent, h, type SVGAttributes } from 'vue'

// 沿用 Ant Filled 文件轮廓和画布，镂空箭头表示移出或移入文件。
const filePath = 'M854.6 288.7c6 6 9.4 14.1 9.4 22.6V928c0 17.7-14.3 32-32 32H192c-17.7 0-32-14.3-32-32V96c0-17.7 14.3-32 32-32h424.7c8.5 0 16.7 3.4 22.7 9.4l215.2 215.3zM790.2 326L602 137.8V326h188.2z'

function taskTransferIcon(name: string, icon: string, arrowPath: string) {
  const glyph = (attrs: SVGAttributes) => h('svg', { ...attrs, 'data-icon': icon }, [
    h('path', { d: `${filePath}${arrowPath}`, 'fill-rule': 'evenodd' }),
  ])
  return defineComponent({
    name,
    setup: () => () => h(Icon, { component: glyph, viewBox: '64 64 896 896' }),
  })
}

export const ExportTaskFilled = taskTransferIcon('ExportTaskFilled', 'file-export', 'M344 688 552 480H440V384H728V672H632V560L424 768Z')
export const ImportTaskFilled = taskTransferIcon('ImportTaskFilled', 'file-import', 'M728 464 520 672H632V768H344V480H440V592L648 384Z')
