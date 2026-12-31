import { useId, type SVGProps } from "react";

type IconProps = SVGProps<SVGSVGElement>;

// Logos of the services an alert channel can send to. Builds that add alert channels to the app import them.
export const Icons = {
	slackIcon: (props: IconProps) => (
		<svg width="24" height="24" viewBox="0 0 16 16" fill="none" xmlns="http://www.w3.org/2000/svg" {...props}>
			<g clipPath="url(#clip0_149_4217)">
				<path
					d="M3.32598 9.99637C3.32598 10.9161 2.58268 11.6594 1.66299 11.6594C0.743307 11.6594 0 10.9161 0 9.99637C0 9.07668 0.743307 8.33337 1.66299 8.33337H3.32598V9.99637ZM4.15748 9.99637C4.15748 9.07668 4.90079 8.33337 5.82047 8.33337C6.74016 8.33337 7.48346 9.07668 7.48346 9.99637V14.1538C7.48346 15.0735 6.74016 15.8168 5.82047 15.8168C4.90079 15.8168 4.15748 15.0735 4.15748 14.1538V9.99637Z"
					fill="#E01E5A"
				/>
				<path
					d="M5.83307 3.32598C4.91339 3.32598 4.17008 2.58268 4.17008 1.66299C4.17008 0.743307 4.91339 0 5.83307 0C6.75276 0 7.49606 0.743307 7.49606 1.66299V3.32598H5.83307ZM5.83307 4.17008C6.75276 4.17008 7.49606 4.91339 7.49606 5.83307C7.49606 6.75276 6.75276 7.49606 5.83307 7.49606H1.66299C0.743307 7.49606 0 6.75276 0 5.83307C0 4.91339 0.743307 4.17008 1.66299 4.17008H5.83307Z"
					fill="#36C5F0"
				/>
				<path
					d="M12.4915 5.83307C12.4915 4.91339 13.2348 4.17008 14.1545 4.17008C15.0741 4.17008 15.8174 4.91339 15.8174 5.83307C15.8174 6.75276 15.0741 7.49606 14.1545 7.49606H12.4915V5.83307ZM11.66 5.83307C11.66 6.75276 10.9167 7.49606 9.99698 7.49606C9.07729 7.49606 8.33398 6.75276 8.33398 5.83307V1.66299C8.33398 0.743307 9.07729 0 9.99698 0C10.9167 0 11.66 0.743307 11.66 1.66299V5.83307Z"
					fill="#2EB67D"
				/>
				<path
					d="M9.99698 12.4909C10.9167 12.4909 11.66 13.2342 11.66 14.1538C11.66 15.0735 10.9167 15.8168 9.99698 15.8168C9.07729 15.8168 8.33398 15.0735 8.33398 14.1538V12.4909H9.99698ZM9.99698 11.6594C9.07729 11.6594 8.33398 10.9161 8.33398 9.99637C8.33398 9.07668 9.07729 8.33337 9.99698 8.33337H14.1671C15.0867 8.33337 15.83 9.07668 15.83 9.99637C15.83 10.9161 15.0867 11.6594 14.1671 11.6594H9.99698Z"
					fill="#ECB22E"
				/>
			</g>
			<defs>
				<clipPath id="clip0_149_4217">
					<rect width="16" height="16" fill="white" />
				</clipPath>
			</defs>
		</svg>
	),
	pagerDutyIcon: (props: IconProps) => (
		<svg
			width="24"
			height="24"
			viewBox="0 0 256 372"
			version="1.1"
			xmlns="http://www.w3.org/2000/svg"
			preserveAspectRatio="xMidYMid"
			{...props}
		>
			<g>
				<path
					d="M54.5538972,272.557214 L54.5538972,371.475954 L0,371.475954 L0,272.557214 L54.5538972,272.557214 Z M109.046548,0.000774792703 C155.791517,0.0522613599 176.052007,2.70434494 204.842454,18.2553897 C236.470978,35.2371476 256,68.9883914 256,111.018242 C256,150.076285 240.079602,183.827529 209.512438,203.993367 C181.492537,222.6733 149.651741,225.220564 107.197347,225.220564 L107.197347,225.220564 L0,225.220564 L0,0 Z M117.785558,47.7544491 L116.112769,47.761194 L54.5538972,48.185738 L54.5538972,178.096186 L119.721393,178.096186 C165.359867,178.096186 200.172471,159.840796 200.172471,111.655058 C200.172471,66.8656716 172.15257,47.3366501 116.112769,47.761194 Z"
					fill="#06AC38"
				></path>
			</g>
		</svg>
	),
	microsoftTeamsIcon: (props: IconProps) => {
		const gid = useId();
		return (
			<svg xmlns="http://www.w3.org/2000/svg" fill="none" viewBox="4 4 36 38" {...props}>
				<path
					fill={`url(#${gid}-a)`}
					d="M21.9999 20h12c3.3137 0 6 2.6863 6 6v10c0 3.3137-2.6863 6-6 6s-6-2.6863-6-6V26c0-3.3137-2.6863-6-6-6"
				/>
				<path
					fill={`url(#${gid}-b)`}
					d="M7.99988 24c0-3.3137 2.68632-6 6.00002-6h8c3.3137 0 6 2.6863 6 6v12c0 3.3137 2.6863 6 6 6l-16.0001-.0001c-5.5228 0-9.99992-4.4771-9.99992-10z"
				/>
				<path
					fill={`url(#${gid}-c)`}
					fillOpacity=".7"
					d="M7.99988 24c0-3.3137 2.68632-6 6.00002-6h8c3.3137 0 6 2.6863 6 6v12c0 3.3137 2.6863 6 6 6l-16.0001-.0001c-5.5228 0-9.99992-4.4771-9.99992-10z"
				/>
				<path
					fill={`url(#${gid}-d)`}
					fillOpacity=".7"
					d="M7.99988 24c0-3.3137 2.68632-6 6.00002-6h8c3.3137 0 6 2.6863 6 6v12c0 3.3137 2.6863 6 6 6l-16.0001-.0001c-5.5228 0-9.99992-4.4771-9.99992-10z"
				/>
				<path fill={`url(#${gid}-e)`} d="M32.9999 18c2.7614 0 5-2.2386 5-5s-2.2386-5-5-5-5 2.2386-5 5 2.2386 5 5 5" />
				<path fill={`url(#${gid}-f)`} fillOpacity=".46" d="M32.9999 18c2.7614 0 5-2.2386 5-5s-2.2386-5-5-5-5 2.2386-5 5 2.2386 5 5 5" />
				<path fill={`url(#${gid}-g)`} fillOpacity=".4" d="M32.9999 18c2.7614 0 5-2.2386 5-5s-2.2386-5-5-5-5 2.2386-5 5 2.2386 5 5 5" />
				<path fill={`url(#${gid}-h)`} d="M17.9999 16c3.3137 0 6-2.6863 6-6 0-3.31371-2.6863-6-6-6s-6 2.68629-6 6c0 3.3137 2.6863 6 6 6" />
				<path
					fill={`url(#${gid}-i)`}
					fillOpacity=".6"
					d="M17.9999 16c3.3137 0 6-2.6863 6-6 0-3.31371-2.6863-6-6-6s-6 2.68629-6 6c0 3.3137 2.6863 6 6 6"
				/>
				<path
					fill={`url(#${gid}-j)`}
					fillOpacity=".5"
					d="M17.9999 16c3.3137 0 6-2.6863 6-6 0-3.31371-2.6863-6-6-6s-6 2.68629-6 6c0 3.3137 2.6863 6 6 6"
				/>
				<rect width="16" height="16" x="4" y="23" fill={`url(#${gid}-k)`} rx="3.25" />
				<rect width="16" height="16" x="4" y="23" fill={`url(#${gid}-l)`} fillOpacity=".7" rx="3.25" />
				<path fill="#fff" d="M15.4792 28.1054h-2.4471v7.466h-2.0648v-7.466H8.52014v-1.6768h6.95906z" />
				<defs>
					<radialGradient
						id={`${gid}-a`}
						cx="0"
						cy="0"
						r="1"
						gradientTransform="matrix(13.4784 0 0 33.2694 39.7967 22.1739)"
						gradientUnits="userSpaceOnUse"
					>
						<stop stopColor="#a98aff" />
						<stop offset=".14" stopColor="#8c75ff" />
						<stop offset=".565" stopColor="#5f50e2" />
						<stop offset=".9" stopColor="#3c2cb8" />
					</radialGradient>
					<radialGradient
						id={`${gid}-b`}
						cx="0"
						cy="0"
						r="1"
						gradientTransform="rotate(68.1539 -7.71566095 14.71355834)scale(32.752 33.1231)"
						gradientUnits="userSpaceOnUse"
					>
						<stop stopColor="#85c2ff" />
						<stop offset=".69" stopColor="#7588ff" />
						<stop offset="1" stopColor="#6459fe" />
					</radialGradient>
					<radialGradient
						id={`${gid}-d`}
						cx="0"
						cy="0"
						r="1"
						gradientTransform="rotate(113.326 8.09285255 17.64474501)scale(19.2186 15.4273)"
						gradientUnits="userSpaceOnUse"
					>
						<stop stopColor="#bd96ff" />
						<stop offset=".686685" stopColor="#bd96ff" stopOpacity="0" />
					</radialGradient>
					<radialGradient
						id={`${gid}-e`}
						cx="0"
						cy="0"
						r="1"
						gradientTransform="matrix(0 -10 12.6216 0 32.9999 11.5714)"
						gradientUnits="userSpaceOnUse"
					>
						<stop offset=".268201" stopColor="#6868f7" />
						<stop offset="1" stopColor="#3923b1" />
					</radialGradient>
					<radialGradient
						id={`${gid}-f`}
						cx="0"
						cy="0"
						r="1"
						gradientTransform="rotate(40.0516 -.03068196 44.8729095)scale(7.14629 10.3363)"
						gradientUnits="userSpaceOnUse"
					>
						<stop offset=".270711" stopColor="#a1d3ff" />
						<stop offset=".813393" stopColor="#a1d3ff" stopOpacity="0" />
					</radialGradient>
					<radialGradient
						id={`${gid}-g`}
						cx="0"
						cy="0"
						r="1"
						gradientTransform="rotate(-41.6581 32.11799918 -43.41948423)scale(8.51275 20.8824)"
						gradientUnits="userSpaceOnUse"
					>
						<stop stopColor="#e3acfd" />
						<stop offset=".816041" stopColor="#9fa2ff" stopOpacity="0" />
					</radialGradient>
					<radialGradient
						id={`${gid}-h`}
						cx="0"
						cy="0"
						r="1"
						gradientTransform="matrix(0 -12 15.146 0 17.9999 8.28571)"
						gradientUnits="userSpaceOnUse"
					>
						<stop offset=".268201" stopColor="#8282ff" />
						<stop offset="1" stopColor="#3923b1" />
					</radialGradient>
					<radialGradient
						id={`${gid}-i`}
						cx="0"
						cy="0"
						r="1"
						gradientTransform="rotate(40.0516 -3.15465147 21.41641466)scale(8.57554 12.4035)"
						gradientUnits="userSpaceOnUse"
					>
						<stop offset=".270711" stopColor="#a1d3ff" />
						<stop offset=".813393" stopColor="#a1d3ff" stopOpacity="0" />
					</radialGradient>
					<radialGradient
						id={`${gid}-j`}
						cx="0"
						cy="0"
						r="1"
						gradientTransform="rotate(-41.6581 20.38180375 -26.51566158)scale(10.2153 25.0589)"
						gradientUnits="userSpaceOnUse"
					>
						<stop stopColor="#e3acfd" />
						<stop offset=".816041" stopColor="#9fa2ff" stopOpacity="0" />
					</radialGradient>
					<radialGradient
						id={`${gid}-k`}
						cx="0"
						cy="0"
						r="1"
						gradientTransform="rotate(45 -25.76345597 16.32842712)scale(22.6274)"
						gradientUnits="userSpaceOnUse"
					>
						<stop offset=".046875" stopColor="#688eff" />
						<stop offset=".946875" stopColor="#230f94" />
					</radialGradient>
					<radialGradient
						id={`${gid}-l`}
						cx="0"
						cy="0"
						r="1"
						gradientTransform="matrix(0 11.2 -13.0702 0 12 32.6)"
						gradientUnits="userSpaceOnUse"
					>
						<stop offset=".570647" stopColor="#6965f6" stopOpacity="0" />
						<stop offset="1" stopColor="#8f8fff" />
					</radialGradient>
					<linearGradient id={`${gid}-c`} x1="20.5936" x2="20.5936" y1="18" y2="42" gradientUnits="userSpaceOnUse">
						<stop offset=".801159" stopColor="#6864f6" stopOpacity="0" />
						<stop offset="1" stopColor="#5149de" />
					</linearGradient>
				</defs>
			</svg>
		);
	},
};
