import type { ParseKeys } from "i18next";
import { useTranslation } from "react-i18next";
import { dateFnsLocale } from "@/lib/i18n/dateLocale";
import { getSupportedTimezones } from "@/lib/timezones";
import { cn } from "@/lib/utils";
import { isCalendarPeriod } from "@/lib/utils/timeRange";
import { useIsMobile } from "@/hooks/use-mobile";
import { TZDate, tz, tzName } from "@date-fns/tz";
import { format } from "date-fns";
import { Calendar as CalendarIcon, Globe, XIcon } from "lucide-react";
import React, { lazy, Suspense, useEffect, useMemo } from "react";
import type { DateRange } from "react-day-picker";
import { Button } from "./button";
import { dateOnlyDisabledDays, formatDateOnly, parseDateOnly } from "./datePicker.utils";
import { ComboboxSelect } from "./combobox";
import { Label } from "./label";
import { Popover, PopoverContent, PopoverTrigger } from "./popover";
import { Skeleton } from "./skeleton";
import { TimePicker, TimeValue } from "./timePicker";

const Calendar = lazy(() => import("./calendar").then((mod) => ({ default: mod.Calendar })));

export type TimeRange = {
	from: TimeValue;
	to: TimeValue;
};

/**
 * Builds the searchable timezone option list. Each label pairs the IANA id
 * with its short abbreviation in the given zone (e.g. "America/New_York (EST)").
 */
function buildTimezoneOptions(referenceDate: Date): { label: string; value: string }[] {
	const zones = getSupportedTimezones();
	return zones.map((zone) => {
		let abbr = "";
		try {
			abbr = tzName(zone, referenceDate, "short");
		} catch {
			// Some runtimes may not resolve an abbreviation; fall back to id only.
		}
		return { value: zone, label: abbr ? `${zone} (${abbr})` : zone };
	});
}

interface DatePickerWithRangeProps extends React.HTMLAttributes<HTMLDivElement> {
	buttonClassName?: string;
	triggerLabel?: string;
	onTrigger?: (
		e: React.MouseEvent<HTMLButtonElement>,
		range: {
			from: { date?: Date; time: TimeValue };
			to: { date: Date; time: TimeValue };
		},
	) => void;
}

interface DateTimePickerWithRangeProps extends DatePickerWithRangeProps {
	popupAlignment?: "start" | "end" | "center";
	onDateTimeUpdate?: (date: DateRange) => void;
	onPredefinedPeriodChange?: (period: string | undefined) => void;
	dateTime?: DateRange;
	preDefinedPeriods?: { label: string; value: string; labelKey?: ParseKeys<"common"> }[];
	predefinedPeriod?: string;
	disabledBefore?: Date;
	disabledAfter?: Date;
	open?: boolean;
	onOpenChange?: (open: boolean) => void;
	/** Optional data-testid for the trigger button (e.g. for E2E tests) */
	triggerTestId?: string;
	/** Enables the timezone display + selection UI. When false/undefined, dates are handled in browser-local time (unchanged). */
	showTimezone?: boolean;
	/** Controlled active IANA timezone (e.g. "America/New_York"). Only used when showTimezone is true. */
	timezone?: string;
	/** Fired when the user picks a new timezone from the dropdown. */
	onTimezoneChange?: (timezone: string) => void;
	/** Disables the trigger, so the range can be shown but not changed. */
	disabled?: boolean;
}

export function DateTimePickerWithRange(props: DateTimePickerWithRangeProps) {
	const { t, i18n } = useTranslation("common");
	const isMobile = useIsMobile();
	const periodLabel = (period?: { label: string; labelKey?: ParseKeys<"common"> }) =>
		period?.labelKey ? t(period.labelKey) : period?.label;
	const { className, buttonClassName, triggerLabel, onTrigger, dateTime } = props;
	const activeTimezone = props.showTimezone ? props.timezone : undefined;

	/** Extract wall-clock hours/minutes from a Date, interpreting in the active timezone when set. */
	const extractTime = (d: Date | undefined, fallback: TimeValue): TimeValue => {
		if (!d) return fallback;
		if (activeTimezone) {
			// Read wall-clock in the target zone
			const zoned = new TZDate(d.getTime(), activeTimezone);
			return { hour: zoned.getHours(), minute: zoned.getMinutes() };
		}
		return { hour: d.getHours(), minute: d.getMinutes() };
	};

	const [date, setDate] = React.useState<DateRange | undefined>(dateTime);
	const [timeValue, setTimeValue] = React.useState<TimeRange>({
		from: extractTime(dateTime?.from, { hour: 0, minute: 0 }),
		to: extractTime(dateTime?.to, { hour: 23, minute: 59 }),
	});
	const [isOpen, setIsOpen] = React.useState<boolean>(false);
	const [predefinedPeriod, setPredefinedPeriod] = React.useState<string | undefined>(props.predefinedPeriod);

	// Naming every timezone takes tens of milliseconds, so the list is built when the picker first opens. It is kept
	// from then on, so it does not empty while the picker plays its closing animation.
	const popoverOpen = props.open ?? isOpen;
	const [listTimezones, setListTimezones] = React.useState(popoverOpen);
	if (popoverOpen && !listTimezones) setListTimezones(true);
	const timezoneOptions = useMemo(
		() => (props.showTimezone && listTimezones ? buildTimezoneOptions(new Date()) : []),
		[props.showTimezone, listTimezones, activeTimezone],
	);

	const disabledDateRange = useMemo(() => {
		if (!props.disabledBefore && !props.disabledAfter) return undefined;
		let range: any = {};
		if (props.disabledBefore) range["before"] = props.disabledBefore;
		if (props.disabledAfter) range["after"] = props.disabledAfter;
		return range;
	}, [props.disabledBefore, props.disabledAfter]);

	const printTimeValue = (timeObj: TimeValue): string => {
		// Validate input
		if (!timeObj || timeObj.hour < 0 || timeObj.hour >= 24 || timeObj.minute < 0 || timeObj.minute >= 60) {
			return "";
		}

		let hour = ((timeObj.hour + 11) % 12) + 1; // Convert hour to 12-hour format
		let period = timeObj.hour >= 12 ? t("datePicker.pm") : t("datePicker.am"); // Determine AM/PM
		let minute = timeObj.minute.toString().padStart(2, "0"); // Ensure the minute has two digits

		return `${hour}:${minute} ${period}`;
	};

	/**
	 * Combine a calendar date and a wall-clock time into an absolute Date.
	 * When `activeTimezone` is set, the wall-clock is interpreted in that zone
	 * (via TZDate) so the returned epoch reflects the correct absolute instant.
	 */
	const getDateTime = (date: Date | undefined, time: TimeValue | undefined | null): Date | undefined => {
		if (!date || !time) return undefined;

		if (activeTimezone) {
			// Interpret wall-clock in the target timezone → correct absolute instant.
			const zoned = new TZDate(date.getTime(), activeTimezone);
			return new TZDate(zoned.getFullYear(), zoned.getMonth(), zoned.getDate(), time.hour, time.minute, 0, 0, activeTimezone);
		}

		// Local-time path (unchanged legacy behavior).
		const dateAtMidnight = new Date(date.getFullYear(), date.getMonth(), date.getDate());
		const epochTime = dateAtMidnight.getTime() + time.hour * 60 * 60 * 1000 + time.minute * 60 * 1000;
		return new Date(epochTime);
	};

	/** Format a date for the trigger button, respecting the active timezone. */
	const formatDate = (d: Date, fmt: string): string => {
		const locale = dateFnsLocale(i18n.resolvedLanguage);
		if (activeTimezone) return format(d, fmt, { in: tz(activeTimezone), locale });
		return format(d, fmt, { locale });
	};

	/** Short timezone abbreviation for the trigger button label. */
	const tzAbbreviation = useMemo(() => {
		if (!activeTimezone) return "";
		try {
			return tzName(activeTimezone, new Date(), "short");
		} catch {
			return "";
		}
	}, [activeTimezone]);

	useEffect(() => {
		setDate(dateTime);
		setTimeValue({
			from: extractTime(dateTime?.from, { hour: 0, minute: 0 }),
			to: extractTime(dateTime?.to, { hour: 23, minute: 59 }),
		});
		// eslint-disable-next-line react-hooks/exhaustive-deps
	}, [dateTime, activeTimezone]);

	useEffect(() => {
		setPredefinedPeriod(props.predefinedPeriod);
	}, [props.predefinedPeriod]);

	return (
		<div className={cn("grid gap-2", className)}>
			<Popover
				open={popoverOpen}
				onOpenChange={(open) => {
					setIsOpen(open);
					props.onOpenChange && props.onOpenChange(open);
				}}
			>
				<PopoverTrigger asChild>
					<Button
						id="date"
						variant="outline"
						disabled={props.disabled}
						data-testid={props.triggerTestId}
						className={cn(
							"justify-start text-left font-normal",
							!date && "text-content-disabled",
							buttonClassName,
							isOpen && "border-black",
						)}
					>
						<CalendarIcon className="h-4 w-4" strokeWidth={1.5} />
						{predefinedPeriod ? (
							// Sliding periods (last hour, last 7 days) are durations and timezone-independent,
							// so they carry no badge. Calendar periods (today, this week) start at local
							// midnight, so the badge says whose midnight.
							<span>
								{periodLabel(props.preDefinedPeriods?.find((p) => p.value === predefinedPeriod))}
								{props.showTimezone && tzAbbreviation && isCalendarPeriod(predefinedPeriod) ? ` · ${tzAbbreviation}` : ""}
							</span>
						) : (
							<>
								{dateTime?.from ? (
									dateTime.to ? (
										<>
											{formatDate(dateTime.from, "LLL dd, y")} {printTimeValue(timeValue?.from)} - {formatDate(dateTime.to, "LLL dd, y")}{" "}
											{printTimeValue(timeValue?.to)}
											{props.showTimezone && tzAbbreviation ? ` · ${tzAbbreviation}` : ""}
										</>
									) : (
										formatDate(dateTime.from, "LLL dd, y")
									)
								) : (
									<span>{t("datePicker.pickADate")}</span>
								)}
							</>
						)}
					</Button>
				</PopoverTrigger>
				<PopoverContent
					data-testid="datepicker-popover-content"
					className="w-screen rounded-none border-x-0 p-0 md:w-auto md:rounded-sm md:border-x"
					align={props.popupAlignment ? props.popupAlignment : "start"}
				>
					<div className="flex flex-col gap-2 md:flex-row">
						<div>
							<Suspense fallback={<Skeleton className="m-3 h-[252px] w-[252px] md:w-[512px]" />}>
								<Calendar
									autoFocus
									mode="range"
									timeZone={activeTimezone}
									disabled={disabledDateRange}
									defaultMonth={date?.from}
									selected={date}
									onSelect={(range) => {
										if (!range) return;
										if (!range.to) {
											// here user has selected single date
											range.to = range.from;
										}
										setDate(range);
										setPredefinedPeriod(undefined);
										// Checking if range is different than props.dateTime
										if (
											range.from?.toISOString() !== props.dateTime?.from?.toISOString() ||
											range.to?.toISOString() !== props.dateTime?.to?.toISOString()
										) {
											props.onPredefinedPeriodChange && props.onPredefinedPeriodChange(undefined);
											// Checking if range is valid
											props.onDateTimeUpdate &&
												props.onDateTimeUpdate({
													from: getDateTime(range.from, timeValue?.from),
													to: getDateTime(range.to, timeValue?.to),
												});
										}
									}}
									numberOfMonths={isMobile ? 1 : 2}
									// Phones: spread the columns across the full width but keep rows at cell height,
									// so the day buttons widen instead of growing into tall squares.
									className="max-md:w-full! max-md:[&_td]:aspect-auto max-md:[&_td]:h-(--cell-size) max-md:[&_td_button]:aspect-auto max-md:[&_td_button]:h-full"
								/>
							</Suspense>
							<div className="-mt-1 flex flex-col px-2 pb-1 md:flex-row md:items-center">
								<div className="m-1 flex flex-1 flex-col gap-1">
									<Label className="ml-0.5">{t("datePicker.fromTime")}</Label>
									<TimePicker
										aria-label={t("datePicker.fromTime")}
										className=""
										value={timeValue?.from}
										onChange={(v) => {
											if (!date || !date.from || !v) return;
											setTimeValue({ from: v, to: timeValue.to });
											const nextFrom = getDateTime(date.from, v);
											if (nextFrom?.toISOString() !== props.dateTime?.from?.toISOString()) {
												// Checking if range is valid
												props.onDateTimeUpdate &&
													props.onDateTimeUpdate({
														from: nextFrom,
														to: getDateTime(date.to, timeValue?.to),
													});
											}
										}}
									/>
								</div>
								<div className="m-1 flex flex-1 flex-col gap-1">
									<Label className="ml-0.5">{t("datePicker.toTime")}</Label>
									<TimePicker
										aria-label={t("datePicker.toTime")}
										className=""
										value={timeValue?.to}
										onChange={(v) => {
											if (!date || !date.to || !v) return;
											setTimeValue({ ...timeValue, to: v });
											const nextTo = getDateTime(date.to, v);
											if (nextTo?.toISOString() !== props.dateTime?.to?.toISOString()) {
												props.onDateTimeUpdate &&
													props.onDateTimeUpdate({
														from: getDateTime(date.from, timeValue?.from),
														to: nextTo,
													});
											}
										}}
									/>
								</div>
							</div>
						</div>
						{props.preDefinedPeriods && (
							<div className="grid w-full grid-cols-2 gap-1 border-t p-2 md:flex md:w-[150px] md:flex-col md:border-t-0 md:border-l md:py-2 md:pr-3 md:pl-2">
								{props.preDefinedPeriods.map((period) => (
									<Button
										data-testid={`datepicker-preset-btn-${period.value}`}
										// Phones: long labels (fr, de, ru) wrap and the button grows; desktop stays one line.
										className={cn(
											"h-auto min-h-7.5 w-full text-start text-sm whitespace-normal md:h-7.5 md:whitespace-nowrap",
											predefinedPeriod === period.value && "bg-primary text-primary-foreground",
										)}
										variant="ghost"
										key={period.value}
										onClick={(e) => {
											e.preventDefault();
											e.stopPropagation();
											setPredefinedPeriod(period.value);
											props.onPredefinedPeriodChange && props.onPredefinedPeriodChange(period.value);
										}}
									>
										{periodLabel(period)}
									</Button>
								))}
							</div>
						)}
					</div>
					{props.showTimezone && (
						<div className="flex flex-wrap items-center gap-2 border-t px-3 py-2">
							<Globe className="text-muted-foreground size-4 shrink-0" />
							<Label className="text-muted-foreground shrink-0 text-xs">{t("datePicker.timezone")}</Label>
							<div className="w-full sm:ml-auto sm:w-[260px]">
								<ComboboxSelect
									options={timezoneOptions}
									value={activeTimezone ?? null}
									onValueChange={(v) => {
										if (!v) return;
										props.onTimezoneChange?.(v);
										// Wall-clock stays fixed: re-emit the same calendar day + time
										// interpreted in the newly selected zone so the query shifts.
										if (date?.from && date?.to) {
											const fromInActiveTimezone = activeTimezone ? new TZDate(date.from.getTime(), activeTimezone) : date.from;
											const toInActiveTimezone = activeTimezone ? new TZDate(date.to.getTime(), activeTimezone) : date.to;
											const from = new TZDate(
												fromInActiveTimezone.getFullYear(),
												fromInActiveTimezone.getMonth(),
												fromInActiveTimezone.getDate(),
												timeValue.from.hour,
												timeValue.from.minute,
												0,
												0,
												v,
											);
											const to = new TZDate(
												toInActiveTimezone.getFullYear(),
												toInActiveTimezone.getMonth(),
												toInActiveTimezone.getDate(),
												timeValue.to.hour,
												timeValue.to.minute,
												0,
												0,
												v,
											);
											props.onDateTimeUpdate?.({ from, to });
										}
									}}
									hideClear
									placeholder={t("datePicker.selectTimezone")}
									data-testid="datepicker-timezone-select"
								/>
							</div>
						</div>
					)}
					{triggerLabel && onTrigger && (
						<div className="mt-1 mb-2 flex w-full px-3">
							<Button
								className="ml-auto"
								onClick={(e) => {
									if (!date || !date.from || !date.to) return;
									onTrigger(e, {
										from: { date: date.from, time: timeValue.from },
										to: { date: date.to, time: timeValue.to },
									});
								}}
							>
								{triggerLabel}
							</Button>
						</div>
					)}
				</PopoverContent>
			</Popover>
		</div>
	);
}

interface DateTimePickerProps extends React.HTMLAttributes<HTMLDivElement> {
	buttonClassName?: string;
	buttonVariant?: React.ComponentProps<typeof Button>["variant"];
	triggerLabel?: string;
	onTrigger?: (e: React.MouseEvent<HTMLButtonElement>, dateTime: { date?: Date; time: TimeValue }) => void;
	popupAlignment?: "start" | "end" | "center";
	onDateTimeUpdate?: (dateTime: Date) => void;
	dateTime?: Date;
	disabledBefore?: Date;
	disabledAfter?: Date;
}

export function DateTimePicker(props: DateTimePickerProps) {
	const { t, i18n } = useTranslation("common");
	const { className, buttonClassName, buttonVariant, triggerLabel, onTrigger, dateTime } = props;

	const initialDate = dateTime ? new Date(dateTime) : new Date();
	const [date, setDate] = React.useState<Date | undefined>(initialDate);
	const [timeValue, setTimeValue] = React.useState<TimeValue>({ hour: initialDate.getHours(), minute: initialDate.getMinutes() });
	const [isOpen, setIsOpen] = React.useState<boolean>(false);

	const disabledDateRange = useMemo(() => {
		if (!props.disabledBefore && !props.disabledAfter) return undefined;
		let range: any = {};
		if (props.disabledBefore) range["before"] = props.disabledBefore;
		if (props.disabledAfter) range["after"] = props.disabledAfter;
		return range;
	}, [props.disabledBefore, props.disabledAfter]);

	const printTimeValue = (timeObj: TimeValue): string => {
		// Validate input
		if (!timeObj || timeObj.hour < 0 || timeObj.hour >= 24 || timeObj.minute < 0 || timeObj.minute >= 60) {
			return "";
		}

		let hour = ((timeObj.hour + 11) % 12) + 1; // Convert hour to 12-hour format
		let period = timeObj.hour >= 12 ? t("datePicker.pm") : t("datePicker.am"); // Determine AM/PM
		let minute = timeObj.minute.toString().padStart(2, "0"); // Ensure the minute has two digits

		return `${hour}:${minute} ${period}`;
	};

	const getDateTime = (date: Date | undefined | null, time: TimeValue | undefined | null): Date | undefined => {
		if (!date) return undefined;
		const dateTime = new Date(date);
		if (time) dateTime.setHours(time.hour, time.minute);
		return dateTime;
	};

	useEffect(() => {
		if (dateTime) {
			const newDate = new Date(dateTime);
			setDate(newDate);
			setTimeValue({ hour: newDate.getHours(), minute: newDate.getMinutes() });
		}
	}, [dateTime]);

	return (
		<div className={cn("grid gap-2", className)}>
			<Popover
				modal={true}
				onOpenChange={(open) => {
					setIsOpen(open);
				}}
			>
				<PopoverTrigger asChild>
					<Button
						id="date"
						variant={buttonVariant ?? "default"}
						className={cn(
							"w-max justify-start text-left font-normal",
							!date && "text-content-disabled",
							buttonClassName,
							isOpen && "border-black",
						)}
					>
						<CalendarIcon className="h-4 w-4" strokeWidth={1.5} />
						{date ? (
							<>
								{format(date, "LLL dd, y", { locale: dateFnsLocale(i18n.resolvedLanguage) })} {printTimeValue(timeValue)}
							</>
						) : (
							<span>{t("datePicker.pickADateTime")}</span>
						)}
					</Button>
				</PopoverTrigger>
				<PopoverContent className="w-auto p-0" align={props.popupAlignment ? props.popupAlignment : "start"}>
					<div className="p-2">
						<Suspense fallback={<Skeleton className="m-3 h-[252px] w-[252px]" />}>
							<Calendar
								autoFocus
								mode="single"
								disabled={disabledDateRange}
								defaultMonth={date}
								selected={date}
								onSelect={(selectedDate) => {
									if (!selectedDate) return;
									setDate(selectedDate);

									const newDateTime = getDateTime(selectedDate, timeValue);

									if (newDateTime?.toISOString() !== props.dateTime?.toISOString()) {
										props.onDateTimeUpdate && newDateTime && props.onDateTimeUpdate(newDateTime);
									}
								}}
							/>
						</Suspense>
						<div className="mt-3 flex flex-col gap-1 px-2 pb-2">
							<Label className="ml-0.5">{t("datePicker.time")}</Label>
							<TimePicker
								aria-label={t("datePicker.time")}
								className=""
								value={timeValue}
								onChange={(v) => {
									if (v) setTimeValue(v);

									const newDateTime = getDateTime(date, v);

									if (newDateTime?.toISOString() !== props.dateTime?.toISOString()) {
										props.onDateTimeUpdate && newDateTime && props.onDateTimeUpdate(newDateTime);
									}
								}}
							/>
						</div>
					</div>
					{triggerLabel && onTrigger && (
						<div className="mt-1 mb-2 flex w-full px-3">
							<Button
								className="ml-auto"
								onClick={(e) =>
									onTrigger(e, {
										date: date,
										time: timeValue,
									})
								}
							>
								{triggerLabel}
							</Button>
						</div>
					)}
				</PopoverContent>
			</Popover>
		</div>
	);
}
interface DatePickerProps {
	/** Calendar date as `YYYY-MM-DD`, or "" for none. Date-only, so no timezone shifts it. */
	value: string;
	onChange: (value: string) => void;
	id?: string;
	disabled?: boolean;
	placeholder?: string;
	className?: string;
	"aria-label"?: string;
	disabledBefore?: Date;
	disabledAfter?: Date;
	popupAlignment?: "start" | "end" | "center";
	/** data-testid for the trigger; the clear button gets `<testid>-clear`. */
	"data-testid"?: string;
}

// DatePicker picks a single calendar date with no time; it is the replacement for a native <input type="date">.
export function DatePicker({
	value,
	onChange,
	id,
	disabled,
	placeholder,
	className,
	"aria-label": ariaLabel,
	disabledBefore,
	disabledAfter,
	popupAlignment = "start",
	"data-testid": testId,
}: DatePickerProps) {
	const { t, i18n } = useTranslation("common");
	const [open, setOpen] = React.useState(false);
	const selected = parseDateOnly(value);
	// Disabling while open, e.g. during a save, closes it for good instead of reopening once disabled clears.
	useEffect(() => {
		if (disabled && open) setOpen(false);
	}, [disabled, open]);

	const disabledDays = useMemo(
		() => dateOnlyDisabledDays({ disabled, disabledBefore, disabledAfter }),
		[disabled, disabledBefore, disabledAfter],
	);

	return (
		<div className={cn("flex items-center gap-1", className)}>
			{/* Closed while disabled: the parent can disable the picker with its calendar open. */}
			<Popover open={open && !disabled} onOpenChange={setOpen}>
				<PopoverTrigger asChild disabled={disabled}>
					<Button
						type="button"
						variant="outline"
						id={id}
						disabled={disabled}
						aria-label={ariaLabel}
						data-testid={testId}
						className={cn(
							"h-9 min-w-0 flex-1 justify-start !bg-transparent px-3 text-left font-normal",
							!selected && "text-muted-foreground",
						)}
					>
						<CalendarIcon className="size-4 opacity-50" strokeWidth={1.5} />
						<span className="min-w-0 grow truncate">
							{selected
								? format(selected, "LLL dd, y", { locale: dateFnsLocale(i18n.resolvedLanguage) })
								: (placeholder ?? t("datePicker.pickADate"))}
						</span>
					</Button>
				</PopoverTrigger>
				<PopoverContent className="w-auto p-2" align={popupAlignment}>
					<Suspense fallback={<Skeleton className="m-3 h-[252px] w-[252px]" />}>
						<Calendar
							autoFocus
							mode="single"
							selected={selected}
							defaultMonth={selected}
							disabled={disabledDays}
							onSelect={(next) => {
								if (!next || disabled) return;
								onChange(formatDateOnly(next));
								setOpen(false);
							}}
						/>
					</Suspense>
				</PopoverContent>
			</Popover>
			{/* Beside the trigger, not inside it, so keyboard users can tab to it; the calendar cannot clear a date. */}
			{selected && !disabled && (
				<Button
					type="button"
					variant="ghost"
					size="icon"
					className="text-muted-foreground hover:text-foreground size-7 shrink-0"
					aria-label={t("combobox.clearSelection")}
					data-testid={testId ? `${testId}-clear` : undefined}
					onClick={() => onChange("")}
				>
					<XIcon className="size-3.5" />
				</Button>
			)}
		</div>
	);
}