import { cn } from '@/lib/cn';

export type CourierCatPose = 'success' | 'empty' | 'shield' | 'stamp' | 'analytics' | 'toast';

interface CourierCatProps {
  pose: CourierCatPose;
  className?: string;
}

/*
  Ori 折纸信使小猫吉祥物（纯本地内联 SVG，零外网请求）：
  采用一致的炭墨手绘轮廓线 (#1F1E1B) 与三色荧光笔局部点缀，
  分别服务于建链成功、空列表、权限/风控守护、拦截印章、统计图表与轻量提示。
*/
export function CourierCat({ pose, className }: CourierCatProps) {
  if (pose === 'success') {
    return (
      <svg
        viewBox="0 0 140 110"
        fill="none"
        aria-hidden="true"
        className={cn('size-24 select-none', className)}
      >
        <circle cx="64" cy="62" r="38" fill="#A7F3D0" fillOpacity="0.55" />
        <path
          d="M38 70C38 36 98 36 98 70"
          stroke="#1F1E1B"
          strokeWidth="2.2"
          strokeLinecap="round"
        />
        <path
          d="M40 94C38 80 42 68 48 64L52 52L60 60C65 59 71 59 76 60L84 52L88 64C94 68 98 80 96 94H40Z"
          fill="#FFFFFF"
          stroke="#1F1E1B"
          strokeWidth="2.2"
          strokeLinejoin="round"
        />
        <rect
          x="33"
          y="64"
          width="8"
          height="15"
          rx="4"
          fill="#FEF08A"
          stroke="#1F1E1B"
          strokeWidth="2"
        />
        <rect
          x="95"
          y="64"
          width="8"
          height="15"
          rx="4"
          fill="#FEF08A"
          stroke="#1F1E1B"
          strokeWidth="2"
        />
        <path
          d="M56 72C58 69 61 69 63 72M73 72C75 69 78 69 80 72"
          stroke="#1F1E1B"
          strokeWidth="2"
          strokeLinecap="round"
        />
        <path
          d="M64 78C66 81 70 81 72 78"
          stroke="#1F1E1B"
          strokeWidth="1.8"
          strokeLinecap="round"
        />
        <path d="M88 52L116 26" stroke="#1F1E1B" strokeWidth="1.6" strokeDasharray="3 3" />
        <path
          d="M128 14L104 24L114 30L118 40L128 14Z"
          fill="#FEF08A"
          stroke="#1F1E1B"
          strokeWidth="2"
          strokeLinejoin="round"
        />
      </svg>
    );
  }

  if (pose === 'empty') {
    return (
      <svg
        viewBox="0 0 160 110"
        fill="none"
        aria-hidden="true"
        className={cn('h-24 w-36 select-none', className)}
      >
        <circle cx="56" cy="60" r="34" fill="#FEF08A" fillOpacity="0.45" />
        {/* 小信箱 */}
        <path
          d="M88 50C88 38 98 32 110 32H126C136 32 142 40 142 52V78H88V50Z"
          fill="#FFFFFF"
          stroke="#1F1E1B"
          strokeWidth="2.2"
          strokeLinejoin="round"
        />
        <path d="M115 78V98" stroke="#1F1E1B" strokeWidth="2.4" strokeLinecap="round" />
        <path d="M90 50C98 50 104 56 104 78" stroke="#1F1E1B" strokeWidth="2" />
        <path d="M128 22V44" stroke="#1F1E1B" strokeWidth="1.8" strokeLinecap="round" />
        <rect
          x="128"
          y="22"
          width="11"
          height="8"
          rx="1.5"
          fill="#FDBA74"
          stroke="#1F1E1B"
          strokeWidth="1.8"
          strokeLinejoin="round"
        />
        {/* 探头的小猫 */}
        <path
          d="M36 96C34 80 38 66 44 62L47 48L56 56C61 55 67 55 72 56L80 48L83 62C88 66 90 80 88 96H36Z"
          fill="#FFFFFF"
          stroke="#1F1E1B"
          strokeWidth="2.2"
          strokeLinejoin="round"
        />
        <circle cx="56" cy="70" r="2.5" fill="#1F1E1B" />
        <circle cx="72" cy="70" r="2.5" fill="#1F1E1B" />
        <path
          d="M62 76C64 78 66 78 68 76"
          stroke="#1F1E1B"
          strokeWidth="1.8"
          strokeLinecap="round"
        />
        <path
          d="M94 13C98 8 104 9 104 14C104 18 99 19 99 22"
          stroke="#1F1E1B"
          strokeWidth="1.8"
          strokeLinecap="round"
        />
        <circle cx="99" cy="26" r="1.2" fill="#1F1E1B" />
      </svg>
    );
  }

  if (pose === 'shield') {
    return (
      <svg
        viewBox="0 0 150 110"
        fill="none"
        aria-hidden="true"
        className={cn('h-24 w-32 select-none', className)}
      >
        <circle cx="76" cy="58" r="36" fill="#A7F3D0" fillOpacity="0.45" />
        {/* 放大镜与内部小盾牌 */}
        <circle cx="48" cy="56" r="22" fill="#FFFFFF" stroke="#1F1E1B" strokeWidth="2.2" />
        <path
          d="M36 47L48 42L60 47V57C60 64 54.5 68.5 48 71C41.5 68.5 36 64 36 57V47Z"
          fill="#A7F3D0"
          stroke="#1F1E1B"
          strokeWidth="2"
          strokeLinejoin="round"
        />
        <path
          d="M43 56L46.5 59.5L53.5 52.5"
          stroke="#1F1E1B"
          strokeWidth="2"
          strokeLinecap="round"
          strokeLinejoin="round"
        />
        <path d="M64 72L74 83" stroke="#1F1E1B" strokeWidth="3" strokeLinecap="round" />
        {/* 小猫 */}
        <path
          d="M78 94C76 78 80 64 86 60L89 46L98 54C103 53 109 53 114 54L122 46L125 60C130 64 132 78 130 94H78Z"
          fill="#FFFFFF"
          stroke="#1F1E1B"
          strokeWidth="2.2"
          strokeLinejoin="round"
        />
        <circle cx="98" cy="68" r="2.5" fill="#1F1E1B" />
        <circle cx="114" cy="68" r="2.5" fill="#1F1E1B" />
        <path d="M104 75H108" stroke="#1F1E1B" strokeWidth="2" strokeLinecap="round" />
      </svg>
    );
  }

  if (pose === 'stamp') {
    return (
      <svg
        viewBox="0 0 140 104"
        fill="none"
        aria-hidden="true"
        className={cn('h-24 w-32 select-none', className)}
      >
        <circle cx="70" cy="56" r="34" fill="#FECACA" fillOpacity="0.55" />
        <path
          d="M38 90C36 74 40 62 46 58L49 44L58 52C63 51 69 51 74 52L82 44L85 58C90 62 92 74 90 90H38Z"
          fill="#FFFFFF"
          stroke="#1F1E1B"
          strokeWidth="2.2"
          strokeLinejoin="round"
        />
        <circle cx="58" cy="66" r="2.5" fill="#1F1E1B" />
        <circle cx="74" cy="66" r="2.5" fill="#1F1E1B" />
        {/* 小印章 */}
        <path d="M104 54V72" stroke="#1F1E1B" strokeWidth="4" strokeLinecap="round" />
        <rect
          x="92"
          y="72"
          width="24"
          height="10"
          rx="2"
          fill="#FDBA74"
          stroke="#1F1E1B"
          strokeWidth="2"
        />
        <rect
          x="88"
          y="82"
          width="32"
          height="5"
          rx="1.5"
          fill="#DC2626"
          stroke="#1F1E1B"
          strokeWidth="1.6"
        />
      </svg>
    );
  }

  if (pose === 'analytics') {
    return (
      <svg
        viewBox="0 0 84 68"
        fill="none"
        aria-hidden="true"
        className={cn('h-12 w-16 select-none', className)}
      >
        <path
          d="M16 62C15 50 18 40 23 36L25 25L33 32C37 31 43 31 47 32L55 25L57 36C62 40 64 50 63 62H16Z"
          fill="#FFFFFF"
          stroke="#1F1E1B"
          strokeWidth="2"
          strokeLinejoin="round"
        />
        {/* 小眼镜 */}
        <circle
          cx="33"
          cy="43"
          r="5"
          fill="#FEF08A"
          fillOpacity="0.4"
          stroke="#1F1E1B"
          strokeWidth="1.6"
        />
        <circle
          cx="47"
          cy="43"
          r="5"
          fill="#FEF08A"
          fillOpacity="0.4"
          stroke="#1F1E1B"
          strokeWidth="1.6"
        />
        <path d="M38 43H42" stroke="#1F1E1B" strokeWidth="1.6" />
        <circle cx="33" cy="43" r="1.5" fill="#1F1E1B" />
        <circle cx="47" cy="43" r="1.5" fill="#1F1E1B" />
        {/* 小记录板 */}
        <rect
          x="52"
          y="42"
          width="20"
          height="22"
          rx="3"
          fill="#A7F3D0"
          stroke="#1F1E1B"
          strokeWidth="1.8"
        />
        <path
          d="M57 49H67M57 54H65M57 59H62"
          stroke="#1F1E1B"
          strokeWidth="1.5"
          strokeLinecap="round"
        />
      </svg>
    );
  }

  // pose === 'toast'
  return (
    <svg
      viewBox="0 0 40 36"
      fill="none"
      aria-hidden="true"
      className={cn('size-6 shrink-0 select-none', className)}
    >
      <path
        d="M7 31C6 22 8 15 11 12L13 5L18 10C20 9.5 22 9.5 24 10L29 5L31 12C34 15 35 22 34 31H7Z"
        fill="#FEF08A"
        stroke="#1F1E1B"
        strokeWidth="2"
        strokeLinejoin="round"
      />
      <circle cx="16.5" cy="19" r="1.6" fill="#1F1E1B" />
      <circle cx="24.5" cy="19" r="1.6" fill="#1F1E1B" />
      <path
        d="M19 23C20 24.5 22 24.5 23 23"
        stroke="#1F1E1B"
        strokeWidth="1.5"
        strokeLinecap="round"
      />
    </svg>
  );
}
