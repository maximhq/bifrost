import { NoPermissionView } from "@/components/noPermissionView";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { createFileRoute } from "@tanstack/react-router";
import { useTranslation } from "react-i18next";
import LivePlayground from "./page";

function RouteComponent() {
	const { t } = useTranslation("live");
	const hasAccess = useRbac(RbacResource.ModelProvider, RbacOperation.View);
	return hasAccess ? <LivePlayground /> : <NoPermissionView entity={t("title")} />;
}

export const Route = createFileRoute("/workspace/live")({
	component: RouteComponent,
});
